"""Запуск: docker build -q --target test -t rpg-helper-test ai-helper && docker run --rm rpg-helper-test"""

from __future__ import annotations

import json
import os
import struct
import wave
from concurrent.futures import ProcessPoolExecutor
from multiprocessing import get_context
from types import SimpleNamespace

import httpx
import pytest

from helper import __main__ as loop
from helper import asr, config
from helper.api import Api
from helper.asr import Recognizer, decode, phrases_of
from helper.recap import Ollama, split_source, write_recap


class Server:
    """Сервер игры: раздаёт очередь и запоминает ответы."""

    def __init__(self, segments=(), recaps=()):
        self.segments, self.recaps = list(segments), list(recaps)
        self.results: list[tuple[str, dict]] = []
        self.tokens: set[str] = set()
        self.issued, self.expired = 0, ""

    def __call__(self, request: httpx.Request) -> httpx.Response:
        if request.url.path == "/api/auth/token":
            assert b"client_secret=secret" in request.content
            self.issued += 1
            return httpx.Response(200, json={"access_token": f"t{self.issued}", "expires_in": 3600})
        if request.headers["Authorization"] == self.expired:
            return httpx.Response(401)
        self.tokens.add(request.headers["Authorization"])
        path = request.url.path.removeprefix("/transcript/helper")
        if path == "/segments/claim":
            return self.next_of(self.segments)
        if path == "/recaps/claim":
            return self.next_of(self.recaps)
        if path.endswith("/audio"):
            return httpx.Response(200, content=b"OggS")
        self.results.append((path, json.loads(request.content)))
        return httpx.Response(200, json={"ok": True})

    @staticmethod
    def next_of(queue: list) -> httpx.Response:
        return httpx.Response(200, content=json.dumps(queue.pop(0) if queue else None))

    def api(self) -> Api:
        return Api("http://game/api", "secret", transport=httpx.MockTransport(self))


class FakeRecognizer:
    def __init__(self, broken=(), load_error=None):
        self.broken, self.load_error, self.calls, self.unloaded = set(broken), load_error, 0, False

    def load(self):
        if self.load_error:
            raise self.load_error

    def transcribe(self, path):
        assert path.read_bytes() == b"OggS"
        self.calls += 1
        if self.calls in self.broken:
            raise RuntimeError("битый файл")
        return [{"start_ms": 0, "end_ms": 900, "text": "Я открываю дверь."}]

    def unload(self):
        self.unloaded = True


def ollama(answer="Рассказ.", models=("m",), seen=None) -> Ollama:
    def handle(request):
        if request.url.path == "/api/tags":
            return httpx.Response(200, json={"models": [{"name": name} for name in models]})
        if seen is not None:
            seen.append(json.loads(request.content))
        return httpx.Response(200, json={"message": {"content": answer}})

    return Ollama("http://ollama", "m", transport=httpx.MockTransport(handle))


def test_split_keeps_every_word_and_the_limit():
    source = "\n".join([f"Жук: реплика {n}" for n in range(500)] + ["слово " * 1000])
    parts = split_source(source, 1000)
    assert len(parts) > 5 and all(len(part) <= 1000 for part in parts)
    assert " ".join(parts).split() == source.split()
    assert split_source("  \n ") == []


def test_short_game_takes_one_request_and_long_one_is_joined():
    asked = []

    def chat(system, text):
        asked.append((system, text))
        return f"[{len(asked)}]"

    assert write_recap(chat, "S", "Жук: бью") == "[1]"
    assert asked == [("S", "Жук: бью")]
    asked.clear()
    assert write_recap(chat, "S", "\n".join(["Жук: бью"] * 300), limit=1000) == "[4]"
    assert "часть 1 из 3" in asked[0][0] and asked[-1][1] == "[1]\n\n[2]\n\n[3]"


def test_retellings_too_long_to_join_are_not_cut():
    text = write_recap(lambda s, t: "р" * 600, "S", "\n".join(["Жук: бью"] * 200), limit=1000)
    assert text == "\n\n".join(["р" * 600] * 2)


def test_round_does_speech_then_recaps():
    server = Server(
        segments=[{"id": "s1", "duration_ms": 3000}, {"id": "s2", "duration_ms": 3000}],
        recaps=[{"id": "r1", "system": "S", "source": "Жук: бью"}],
    )
    recognizer, seen = FakeRecognizer(), []
    api = server.api()
    assert (loop.do_segments(api, recognizer), loop.do_recaps(api, ollama(seen=seen))) == (2, 1)
    assert [path for path, _ in server.results] == ["/segments/s1/result", "/segments/s2/result", "/recaps/r1/result"]
    assert server.results[0][1]["phrases"][0]["text"] == "Я открываю дверь."
    assert server.results[2][1] == {"text": "Рассказ."}
    assert server.tokens == {"Bearer t1"}
    assert seen[0]["options"]["num_ctx"] == 16384 and seen[0]["stream"] is False


def test_model_stays_for_the_game_and_leaves_after_it():
    recognizer = FakeRecognizer()
    recognizer.used_at, recognizer.loaded = 1000.0, True
    assert loop.pause_after(recognizer, 1060) == loop.GAME_SECONDS and not recognizer.unloaded
    assert loop.pause_after(recognizer, 1400) == loop.IDLE_SECONDS and recognizer.unloaded
    recognizer.loaded = False
    assert loop.pause_after(recognizer, 1401) == loop.IDLE_SECONDS


def vanish(_):
    os._exit(1)  # как при нехватке памяти


def test_crashed_model_is_a_clear_error_and_the_next_recording_goes_on(tmp_path, monkeypatch):
    source = tmp_path / "a.ogg"
    table_recording(source, [0])
    recognizer = Recognizer("нет такой модели")
    recognizer._process = ProcessPoolExecutor(1, mp_context=get_context("spawn"))
    monkeypatch.setattr(asr, "_transcribe", vanish)
    with pytest.raises(RuntimeError, match="не хватило памяти"):
        recognizer.transcribe(source)
    assert not recognizer.loaded


def test_expired_token_is_replaced_and_the_request_repeated():
    server = Server(segments=[{"id": "s1", "duration_ms": 1}, {"id": "s2", "duration_ms": 1}])
    api = server.api()
    assert api.claim_segment()["id"] == "s1"
    server.expired = "Bearer t1"
    assert api.claim_segment()["id"] == "s2"
    assert server.tokens == {"Bearer t1", "Bearer t2"}


def test_broken_recording_does_not_stop_the_queue():
    server = Server(segments=[{"id": "s1", "duration_ms": 1}, {"id": "s2", "duration_ms": 1}])
    assert loop.do_segments(server.api(), FakeRecognizer(broken={1})) == 1
    assert server.results[0] == ("/segments/s1/result", {"error": "битый файл"})
    assert "phrases" in server.results[1][1]


def test_model_that_will_not_load_returns_the_job():
    server = Server(segments=[{"id": "s1", "duration_ms": 1}])
    with pytest.raises(RuntimeError):
        loop.do_segments(server.api(), FakeRecognizer(load_error=RuntimeError("нет видеопамяти")))
    assert server.results == [("/segments/s1/result", {"release": True})]


def test_no_model_in_ollama_means_no_job_is_taken():
    server = Server(recaps=[{"id": "r1", "system": "S", "source": "x"}])
    assert loop.do_recaps(server.api(), ollama(models=())) == 0
    assert len(server.recaps) == 1


def test_late_result_is_not_an_error():
    def answer(request: httpx.Request) -> httpx.Response:
        signing_in = request.url.path.endswith("/auth/token")
        return httpx.Response(200, json={"access_token": "t"}) if signing_in else httpx.Response(409)

    api = Api("http://game/api", "t", transport=httpx.MockTransport(answer))
    assert api.finish("segments", "s1", {"phrases": []}) is False


def test_phrases_in_milliseconds_without_silence():
    segments = [SimpleNamespace(start=1.5, end=3.25, text=" Бью. "), SimpleNamespace(start=4, end=5, text=" ")]
    assert phrases_of(segments) == [{"start_ms": 1500, "end_ms": 3250, "text": "Бью."}]


def ogg_page(kind: int, granule: int, number: int, packets: list[bytes]) -> bytes:
    sizes = b"".join(bytes([255] * (len(p) // 255) + [len(p) % 255]) for p in packets)
    page = b"OggS\0" + bytes([kind]) + struct.pack("<qIII", granule, 1, number, 0) + bytes([len(sizes)]) + sizes
    page += b"".join(packets)
    crc = 0
    for byte in page:
        crc ^= byte << 24
        for _ in range(8):
            crc = (crc << 1) ^ 0x04C11DB7 if crc & 0x80000000 else crc << 1
            crc &= 0xFFFFFFFF
    return page[:22] + struct.pack("<I", crc) + page[26:]


def table_recording(path, seconds_of_speech: list[float], packets: int = 25) -> None:
    """Как пишет мостик: пакеты по 20 мс только пока говорят, молчание — скачок времени."""
    head = b"OpusHead\x01\x02" + struct.pack("<HIhB", 0, 48000, 0, 0)
    tags = b"OpusTags" + struct.pack("<I", 1) + b"p" + struct.pack("<I", 0)
    pages = [ogg_page(2, 0, 0, [head]), ogg_page(0, 0, 1, [tags])]
    for start in seconds_of_speech:
        for n in range(packets):
            pages.append(ogg_page(0, int(start * 48000) + (n + 1) * 960, len(pages), [b"\xf8\xff\xfe"]))
    path.write_bytes(b"".join(pages))


def test_silence_keeps_its_length(tmp_path):
    """Реплика на 60-й секунде должна остаться на 60-й, хотя между репликами ничего не записано."""
    source, target = tmp_path / "a.ogg", tmp_path / "a.wav"
    table_recording(source, [0, 60])
    assert decode(source, target)
    with wave.open(str(target)) as sound:
        assert sound.getframerate() == 16_000
        assert sound.getnframes() / 16_000 == pytest.approx(60.5, abs=0.2)


def test_recording_without_sound_is_not_an_error(tmp_path):
    source = tmp_path / "a.ogg"
    table_recording(source, [0], packets=1)
    recognizer = Recognizer("нет такой модели")
    assert recognizer.transcribe(source) == [], "модель ради тишины не грузим"
    source.write_bytes(b"nothing")
    with pytest.raises(RuntimeError):
        recognizer.transcribe(source)


def test_config_needs_a_token(tmp_path, monkeypatch):
    for key in ("AI_WORKER_TOKEN", "RPG_API_URL"):
        monkeypatch.delenv(key, raising=False)
    env = tmp_path / ".env"
    env.write_text("# c\nRPG_API_URL=http://localhost:6601/\nAI_WORKER_TOKEN='abc'\n")
    cfg = config.load(env)
    assert (cfg.api_url, cfg.token) == ("http://localhost:6601", "abc")
    with pytest.raises(SystemExit):
        config.load(tmp_path / "none")
