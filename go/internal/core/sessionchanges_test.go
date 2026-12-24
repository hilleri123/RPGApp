package core

import (
	"testing"
	"time"
)

func TestChangeGapsLikePython(t *testing.T) {
	var h changeHub
	now := time.Now()
	if late := h.noteGaps([]int64{1, 2}, now); len(late) != 0 {
		t.Fatalf("первый такт без пропусков: %v", late)
	}
	// 3 и 5 ещё не зафиксированы: ждём их.
	h.noteGaps([]int64{4, 6}, now)
	if len(h.gaps) != 2 {
		t.Fatalf("пропуски %v", h.gaps)
	}
	late := h.noteGaps([]int64{5, 7}, now)
	if !late[5] || len(late) != 1 || len(h.gaps) != 1 {
		t.Fatalf("опоздавшие %v, ждём %v", late, h.gaps)
	}
	// Срок вышел — строку считаем откатом.
	h.noteGaps(nil, now.Add(changeGapWait+time.Second))
	if len(h.gaps) != 0 {
		t.Fatalf("просроченный пропуск остался: %v", h.gaps)
	}
	// Скачок больше предела пропусками не считается.
	h.noteGaps([]int64{7 + changeGapLimit + 5}, now)
	if len(h.gaps) != 0 {
		t.Fatalf("скачок записан пропусками: %d", len(h.gaps))
	}
}

func TestAwareIsoLikePython(t *testing.T) {
	msk := time.FixedZone("MSK", 3*3600)
	for in, want := range map[time.Time]string{
		time.Date(2026, 12, 24, 13, 5, 7, 0, msk):           "2026-12-24T10:05:07+00:00",
		time.Date(2026, 12, 24, 10, 5, 7, 120000, time.UTC): "2026-12-24T10:05:07.000120+00:00",
	} {
		if got := pyAwareIso(in); got != want {
			t.Errorf("%v → %s, ждали %s", in, got, want)
		}
	}
}
