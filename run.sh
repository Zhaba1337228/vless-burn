#!/usr/bin/env bash
# ─────────────────────────────────────────────────────────────
#  vless-burn — интерактивный запуск
# ─────────────────────────────────────────────────────────────
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
BINARY="$SCRIPT_DIR/vless-burn"
CONFIG_FILE="$SCRIPT_DIR/.vless-burn.conf"

# ─── Цвета ───────────────────────────────────────────────────
R='\033[0;31m'  G='\033[0;32m'  Y='\033[1;33m'
B='\033[0;34m'  C='\033[0;36m'  W='\033[1;37m'  N='\033[0m'

# ─── Helpers ─────────────────────────────────────────────────
banner() {
  clear
  echo -e "${C}"
  echo "  ╔══════════════════════════════════════════╗"
  echo "  ║       VLESS Traffic Burner  v1.0         ║"
  echo "  ║       VLESS+Reality  —  чистый Go        ║"
  echo "  ╚══════════════════════════════════════════╝"
  echo -e "${N}"
}

info()  { echo -e "  ${B}[*]${N} $*"; }
ok()    { echo -e "  ${G}[+]${N} $*"; }
warn()  { echo -e "  ${Y}[!]${N} $*"; }
err()   { echo -e "  ${R}[✗]${N} $*"; }
ask()   { echo -ne "  ${W}[?]${N} $*"; }

separator() { echo -e "  ${B}──────────────────────────────────────────${N}"; }

# ─── Сохранение / загрузка конфига ───────────────────────────
save_config() {
  cat > "$CONFIG_FILE" <<EOF
VLESS_URI='$VLESS_URI'
WORKERS=$WORKERS
EOF
  ok "Конфиг сохранён: ${CONFIG_FILE}"
}

load_config() {
  if [[ -f "$CONFIG_FILE" ]]; then
    # shellcheck source=/dev/null
    source "$CONFIG_FILE"
    return 0
  fi
  return 1
}

# ─── Сборка бинаря ───────────────────────────────────────────
build_binary() {
  info "Сборка бинаря..."
  if ! command -v go &>/dev/null; then
    err "Go не найден. Установи: https://go.dev/dl/"
    exit 1
  fi
  GO_VER=$(go version | awk '{print $3}')
  info "Go: ${GO_VER}"

  cd "$SCRIPT_DIR"
  if go build -o "$BINARY" . 2>&1; then
    ok "Собрано: ${BINARY}"
  else
    err "Ошибка сборки. Смотри вывод выше."
    exit 1
  fi
  cd - >/dev/null
}

# ─── Ввод VLESS URI ──────────────────────────────────────────
input_uri() {
  separator
  echo -e "  ${W}VLESS URI${N} (формат: vless://UUID@host:port?...)"
  echo -e "  ${B}Параметры Reality:${N} security=reality&sni=...&pbk=...&sid=...&flow=xtls-rprx-vision"
  echo ""

  if [[ -n "${VLESS_URI:-}" ]]; then
    # Обрезаем URI для показа — не показываем полностью
    local preview
    preview=$(echo "$VLESS_URI" | sed 's/\(vless:\/\/[^@]*\)@/\1@/' | cut -c1-60)
    echo -e "  ${G}Текущий:${N} ${preview}..."
    ask "Оставить? [Enter] / Ввести новый: "
    read -r answer
    if [[ -n "$answer" ]]; then
      VLESS_URI="$answer"
    fi
  else
    ask "Вставь VLESS URI: "
    read -r VLESS_URI
  fi

  # Валидация минимальная
  if [[ "$VLESS_URI" != vless://* ]]; then
    err "URI должен начинаться с vless://"
    VLESS_URI=""
    input_uri
    return
  fi

  ok "URI принят."
}

# ─── Ввод числа воркеров ─────────────────────────────────────
input_workers() {
  separator
  local cpu_count
  cpu_count=$(nproc 2>/dev/null || echo 4)
  local suggested=$(( cpu_count * 2 ))

  echo -e "  ${W}Воркеры${N} — параллельных соединений"
  echo -e "  CPU на машине: ${cpu_count} → рекомендую: ${suggested}"
  echo -e "  Больше воркеров = больше трафика (но нагружает CPU/сеть)"
  echo ""
  ask "Кол-во воркеров [default: ${WORKERS:-$suggested}]: "
  read -r w_input

  if [[ -z "$w_input" ]]; then
    WORKERS="${WORKERS:-$suggested}"
  elif [[ "$w_input" =~ ^[0-9]+$ ]] && (( w_input > 0 )); then
    WORKERS="$w_input"
  else
    warn "Некорректное значение, используется: ${WORKERS:-$suggested}"
    WORKERS="${WORKERS:-$suggested}"
  fi

  ok "Воркеров: ${WORKERS}"
}

# ─── Показ итогового конфига перед запуском ──────────────────
show_summary() {
  separator
  echo -e "  ${W}Итоговая конфигурация:${N}"
  echo ""

  # Парсим из URI для красивого вывода
  local host uuid sni sid flow
  host=$(echo "$VLESS_URI" | grep -oP '(?<=@)[^?]+' || echo "?")
  uuid=$(echo "$VLESS_URI" | grep -oP '(?<=vless://)[^@]+' || echo "?")
  sni=$(echo "$VLESS_URI"  | grep -oP '(?<=sni=)[^&]+' || echo "-")
  sid=$(echo "$VLESS_URI"  | grep -oP '(?<=sid=)[^&]+' || echo "-")
  flow=$(echo "$VLESS_URI" | grep -oP '(?<=flow=)[^&]+' || echo "-")

  printf "  %-10s %s\n" "Сервер:"  "${host}"
  printf "  %-10s %s\n" "UUID:"    "${uuid:0:8}...${uuid: -4}"
  printf "  %-10s %s\n" "SNI:"     "${sni}"
  printf "  %-10s %s\n" "ShortID:" "${sid}"
  printf "  %-10s %s\n" "Flow:"    "${flow}"
  printf "  %-10s %s\n" "Воркеры:" "${WORKERS}"
  echo ""

  warn "Reality: этот билд использует Go TLS fingerprint (не Chrome uTLS)."
  warn "Если сервер отклоняет — добавь utls или убери строгий fingerprint."
  separator
}

# ─── Главное меню ─────────────────────────────────────────────
main_menu() {
  banner
  separator
  echo -e "  ${W}Меню:${N}"
  echo ""
  echo -e "  ${G}1)${N} Запустить с текущим конфигом"
  echo -e "  ${G}2)${N} Настроить и запустить"
  echo -e "  ${G}3)${N} Только пересобрать бинарь"
  echo -e "  ${G}4)${N} Показать сохранённый конфиг"
  echo -e "  ${R}0)${N} Выход"
  echo ""
  separator
  ask "Выбор: "
  read -r choice

  case "$choice" in
    1)
      if [[ -z "${VLESS_URI:-}" ]]; then
        warn "Конфиг пуст. Сначала настрой."
        sleep 1
        configure_and_run
      else
        run_burn
      fi
      ;;
    2) configure_and_run ;;
    3)
      build_binary
      echo ""
      ask "Нажми Enter для возврата в меню..."
      read -r
      main_menu
      ;;
    4)
      banner
      if [[ -f "$CONFIG_FILE" ]]; then
        ok "Сохранённый конфиг (${CONFIG_FILE}):"
        echo ""
        cat "$CONFIG_FILE" | sed "s/'//" | sed "s/'$//"
      else
        warn "Конфиг не найден."
      fi
      echo ""
      ask "Нажми Enter..."
      read -r
      main_menu
      ;;
    0) echo -e "\n  ${C}Пока.${N}\n"; exit 0 ;;
    *)
      warn "Неверный выбор."
      sleep 0.5
      main_menu
      ;;
  esac
}

configure_and_run() {
  banner
  input_uri
  input_workers
  show_summary

  ask "Сохранить конфиг? [Y/n]: "
  read -r save_ans
  if [[ "${save_ans,,}" != "n" ]]; then
    save_config
  fi

  ask "Запустить прямо сейчас? [Y/n]: "
  read -r run_ans
  if [[ "${run_ans,,}" != "n" ]]; then
    run_burn
  else
    main_menu
  fi
}

# ─── Запуск бернера ──────────────────────────────────────────
run_burn() {
  # Пересобрать если бинарь не существует или исходник новее
  if [[ ! -x "$BINARY" ]] || [[ "$SCRIPT_DIR/main.go" -nt "$BINARY" ]]; then
    build_binary
  fi

  show_summary
  ok "Запуск... Ctrl+C для остановки."
  echo ""

  # Trap для красивого завершения
  trap 'echo -e "\n\n  ${Y}Остановлено.${N}\n"; exit 0' INT TERM

  "$BINARY" "$VLESS_URI" "$WORKERS"
}

# ─── Entrypoint ──────────────────────────────────────────────

# Загружаем сохранённый конфиг если есть
VLESS_URI=""
WORKERS=""
load_config || true

# Если URI передан аргументом — пропускаем меню, сразу запускаем
if [[ $# -ge 1 ]]; then
  VLESS_URI="$1"
  WORKERS="${2:-${WORKERS:-8}}"
  run_burn
  exit 0
fi

main_menu
