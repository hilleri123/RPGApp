# Этапы долгих скриптов с временем и оценкой: что идёт сейчас, сколько заняло в прошлый раз,
# когда примерно закончится. Подключается через source, нужен bash 4+.
#
#   progress_init ~/.cache/my.times build send deploy   # файл с прошлыми временами и план этапов
#   step build "Сборка образов"                          # [1/3] … в прошлый раз 4м10с, готово к ~23:47
#     part build:core "core"                             # кусок этапа со своим прошлым временем
#   step send "Отправка образов"
#   progress_finish                                      # итог и запись времён для следующего раза
#
# Пока этап идёт, раз в минуту печатается «… ещё идёт, прошло N»: по tail видно, что скрипт жив.
# Скрипт сам зовёт _p_ticker_stop в своей ловушке EXIT, чтобы при ошибке не остался тикер.

_P_FILE=""
_P_PLAN=()
_P_KEY=""
_P_TITLE=""
_P_START=0
_P_PART=""
_P_PART_START=0
_P_T0=0
_P_TICKER=""
declare -gA _P_LAST=()
declare -gA _P_NEW=()

# Время по Москве на обеих машинах: часы прода идут в UTC, и строки с него иначе отстают на три часа.
PROGRESS_TZ="${PROGRESS_TZ:-Europe/Moscow}"

_p_now() { TZ="$PROGRESS_TZ" date +%H:%M:%S; }

fmt_dur() {
  local s=$1
  if ((s >= 3600)); then
    printf '%dч%02dм' $((s / 3600)) $((s % 3600 / 60))
  elif ((s >= 60)); then
    printf '%dм%02dс' $((s / 60)) $((s % 60))
  else
    printf '%dс' "$s"
  fi
}

_p_at() { TZ="$PROGRESS_TZ" date -d "+$1 sec" +%H:%M; }

_p_say() { printf '\033[0;36m[%s]\033[0m %s\n' "$(_p_now)" "$*"; }

_p_was() {
  if [[ -n "${_P_LAST[$1]:-}" ]]; then
    printf 'в прошлый раз %s' "$(fmt_dur "${_P_LAST[$1]}")"
  fi
}

_p_ticker_stop() {
  if [[ -n "$_P_TICKER" ]]; then
    kill "$_P_TICKER" 2>/dev/null || true
    wait "$_P_TICKER" 2>/dev/null || true
    _P_TICKER=""
  fi
}

_p_ticker_start() {
  local title=$1 start=$SECONDS last=${2:-} parent=$$
  (
    # sleep в фоне и wait: так TERM обрывает ожидание сразу, а не через минуту.
    nap=""
    trap '[[ -z "$nap" ]] || kill "$nap" 2>/dev/null; exit 0' TERM
    while :; do
      sleep "${PROGRESS_TICK:-60}" &
      nap=$!
      wait "$nap" || exit 0
      kill -0 "$parent" 2>/dev/null || exit 0
      local spent=$((SECONDS - start)) note=""
      if [[ -n "$last" ]]; then
        if ((spent < last)); then
          note=", обычно $(fmt_dur "$last"), осталось ~$(fmt_dur $((last - spent)))"
        else
          note=", дольше обычного ($(fmt_dur "$last"))"
        fi
      fi
      _p_say "   … ${title}: ещё идёт, прошло $(fmt_dur "$spent")${note}"
    done
  ) &
  _P_TICKER=$!
}

progress_init() {
  _P_FILE=$1
  shift
  _P_PLAN=("$@")
  _P_T0=$SECONDS
  _P_LAST=()
  _P_NEW=()
  local k v total=0
  if [[ -f "$_P_FILE" ]]; then
    while read -r k v; do
      if [[ -n "$k" && "$v" =~ ^[0-9]+$ ]]; then _P_LAST[$k]=$v; fi
    done < "$_P_FILE"
  fi
  for k in "${_P_PLAN[@]}"; do total=$((total + ${_P_LAST[$k]:-0})); done
  if ((total > 0)); then
    _p_say "Этапов: ${#_P_PLAN[@]}. В прошлый раз всё заняло $(fmt_dur "$total"), готово примерно к $(_p_at "$total")"
  else
    _p_say "Этапов: ${#_P_PLAN[@]}. Прошлых замеров нет, оценка появится со следующего раза"
  fi
}

_p_part_done() {
  [[ -n "$_P_PART" ]] || return 0
  _P_NEW[$_P_PART]=$((SECONDS - _P_PART_START))
  _P_PART=""
}

step_done() {
  _p_part_done
  [[ -n "$_P_KEY" ]] || return 0
  _p_ticker_stop
  local spent=$((SECONDS - _P_START))
  _P_NEW[$_P_KEY]=$spent
  _p_say "   готово: ${_P_TITLE} за $(fmt_dur "$spent")"
  _P_KEY=""
}

# step ключ "Название" — начать этап из плана (предыдущий закрывается сам).
step() {
  step_done
  _P_KEY=$1
  _P_TITLE=$2
  _P_START=$SECONDS
  local i idx=0 n=${#_P_PLAN[@]} left=0 known=1
  for i in "${!_P_PLAN[@]}"; do
    if [[ "${_P_PLAN[$i]}" == "$1" ]]; then idx=$((i + 1)); fi
  done
  if ((idx > 0)); then
    for ((i = idx - 1; i < n; i++)); do
      if [[ -n "${_P_LAST[${_P_PLAN[$i]}]:-}" ]]; then
        left=$((left + _P_LAST[${_P_PLAN[$i]}]))
      else
        known=0
      fi
    done
  fi
  local head="==> [${idx}/${n}] $2" tail="" was
  was="$(_p_was "$1")"
  if [[ -n "$was" ]]; then tail=" — $was"; fi
  if ((left > 0)); then
    tail="${tail}; до конца ~$(fmt_dur "$left")"
    if ((!known)); then tail="${tail} или больше"; fi
    tail="${tail}, готово к ~$(_p_at "$left")"
  fi
  _p_say "${head}${tail}"
  _p_ticker_start "$2" "${_P_LAST[$1]:-}"
}

# part ключ "Название" — кусок текущего этапа (например, один образ), со своим прошлым временем.
part() {
  _p_part_done
  _P_PART=$1
  _P_PART_START=$SECONDS
  local was
  was="$(_p_was "$1")"
  _p_say "   - $2${was:+ ($was)}"
}

progress_finish() {
  step_done
  _p_ticker_stop
  local total=$((SECONDS - _P_T0)) k
  _p_say "Всё за $(fmt_dur "$total")"
  [[ -n "$_P_FILE" ]] || return 0
  for k in "${!_P_NEW[@]}"; do _P_LAST[$k]=${_P_NEW[$k]}; done
  mkdir -p "$(dirname "$_P_FILE")"
  {
    for k in "${!_P_LAST[@]}"; do printf '%s %s\n' "$k" "${_P_LAST[$k]}"; done
  } | sort > "$_P_FILE.tmp" && mv "$_P_FILE.tmp" "$_P_FILE"
}
