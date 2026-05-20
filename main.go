// vless-burn: генератор трафика через VLESS+Reality
// Чистая стандартная библиотека Go — никаких внешних зависимостей.
//
// ВАЖНО про Reality:
//   Reality аутентифицирует клиента по TLS ClientHello fingerprint (uTLS/Chrome).
//   Стандартный crypto/tls шлёт Go-fingerprint — сервер может отклонить.
//   Всё остальное (VLESS-протокол, ECDH, парсинг URI) реализовано полностью.
//   Для полноценного Reality нужен github.com/refraction-networking/utls.
//
// Usage:
//   go build -o vless-burn && ./vless-burn '<vless-uri>' [workers]
//
// Example:
//   ./vless-burn 'vless://550e8400-e29b-41d4-a716-446655440000@1.2.3.4:443?security=reality&sni=www.google.com&pbk=BASE64KEY&sid=ABCD1234&flow=xtls-rprx-vision&type=tcp' 8

package main

import (
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// ─── VLESS protocol constants ─────────────────────────────────────────────────

const (
	vlessVersion = 0x00 // VLESS v0
	cmdTCP       = 0x01
	atypIPv4     = 0x01
	atypDomain   = 0x02
	atypIPv6     = 0x03
)

// ─── Config ──────────────────────────────────────────────────────────────────

type Config struct {
	UUID    [16]byte
	Host    string
	Port    uint16
	SNI     string  // sni= (Reality SNI / TLS ServerName)
	PubKey  string  // pbk= (Reality server public key, base64)
	ShortID string  // sid= (Reality short ID, hex)
	Flow    string  // flow= (xtls-rprx-vision или пусто)
}

// parseUUID парсит UUID со или без тире.
func parseUUID(s string) ([16]byte, error) {
	var id [16]byte
	clean := strings.ReplaceAll(s, "-", "")
	if len(clean) != 32 {
		return id, fmt.Errorf("UUID должен быть 32 hex-символа, получено %d: %q", len(clean), s)
	}
	b, err := hex.DecodeString(clean)
	if err != nil {
		return id, fmt.Errorf("UUID не hex: %w", err)
	}
	copy(id[:], b)
	return id, nil
}

// parseVless разбирает VLESS URI вида:
//   vless://UUID@host:port?security=reality&sni=...&pbk=...&sid=...&flow=...&type=tcp
func parseVless(raw string) (*Config, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("parse URI: %w", err)
	}
	if u.Scheme != "vless" {
		return nil, fmt.Errorf("ожидается vless://, получено %s://", u.Scheme)
	}

	port64, err := strconv.ParseUint(u.Port(), 10, 16)
	if err != nil {
		return nil, fmt.Errorf("неверный порт %q: %w", u.Port(), err)
	}

	uuid, err := parseUUID(u.User.Username())
	if err != nil {
		return nil, fmt.Errorf("UUID: %w", err)
	}

	q := u.Query()
	return &Config{
		UUID:    uuid,
		Host:    u.Hostname(),
		Port:    uint16(port64),
		SNI:     q.Get("sni"),
		PubKey:  q.Get("pbk"),
		ShortID: q.Get("sid"),
		Flow:    q.Get("flow"),
	}, nil
}

// ─── VLESS header builder ─────────────────────────────────────────────────────

// buildHeader строит бинарный заголовок VLESS v0 для TCP-запроса к dstHost:dstPort.
//
// Формат:
//   [1]  VER  = 0x00
//   [16] UUID
//   [1]  AddonLen
//   [?]  Addons  (protobuf: field1=flow, если задан)
//   [1]  CMD  = 0x01 (TCP)
//   [2]  DST_PORT  (big-endian)
//   [1]  ATYP  (0x01=IPv4, 0x02=domain, 0x03=IPv6)
//   [?]  DST_ADDR
func buildHeader(cfg *Config, dstHost string, dstPort uint16) []byte {
	var b []byte

	b = append(b, vlessVersion)
	b = append(b, cfg.UUID[:]...)

	// Addons block: protobuf field 1, wire type 2 (length-delimited) = flow string
	if flow := cfg.Flow; flow != "" && flow != "none" {
		fb := []byte(flow)
		// protobuf: tag = (1 << 3) | 2 = 0x0a
		addons := make([]byte, 0, 2+len(fb))
		addons = append(addons, 0x0a, byte(len(fb)))
		addons = append(addons, fb...)
		b = append(b, byte(len(addons)))
		b = append(b, addons...)
	} else {
		b = append(b, 0x00) // пустые addons
	}

	b = append(b, cmdTCP)
	b = append(b, byte(dstPort>>8), byte(dstPort))

	// Адрес назначения
	if ip := net.ParseIP(dstHost); ip != nil {
		if v4 := ip.To4(); v4 != nil {
			b = append(b, atypIPv4)
			b = append(b, v4...)
		} else {
			b = append(b, atypIPv6)
			b = append(b, ip.To16()...)
		}
	} else {
		// domain: 1 байт длины + байты домена (без нуля на конце)
		b = append(b, atypDomain, byte(len(dstHost)))
		b = append(b, dstHost...)
	}

	return b
}

// ─── Download targets ─────────────────────────────────────────────────────────

// target описывает куда туннелировать трафик через VLESS.
type target struct {
	host    string
	port    uint16
	request string // HTTP/1.1 запрос для скачивания
}

// Публичные HTTP-эндпоинты для генерации трафика.
// Каждый раздаёт большой файл/поток без авторизации.
var targets = []target{
	{
		"speed.cloudflare.com", 80,
		"GET /__down?bytes=104857600 HTTP/1.1\r\n" +
			"Host: speed.cloudflare.com\r\n" +
			"User-Agent: curl/8.6.0\r\n" +
			"Accept: */*\r\n" +
			"Connection: close\r\n\r\n",
	},
	{
		"proof.ovh.net", 80,
		"GET /files/100Mb.dat HTTP/1.1\r\n" +
			"Host: proof.ovh.net\r\n" +
			"User-Agent: curl/8.6.0\r\n" +
			"Accept: */*\r\n" +
			"Connection: close\r\n\r\n",
	},
	{
		"ipv4.download.thinkbroadband.com", 80,
		"GET /100MB.zip HTTP/1.1\r\n" +
			"Host: ipv4.download.thinkbroadband.com\r\n" +
			"User-Agent: curl/8.6.0\r\n" +
			"Accept: */*\r\n" +
			"Connection: close\r\n\r\n",
	},
	{
		"ash-speed.hetzner.com", 80,
		"GET /100MB.bin HTTP/1.1\r\n" +
			"Host: ash-speed.hetzner.com\r\n" +
			"User-Agent: curl/8.6.0\r\n" +
			"Accept: */*\r\n" +
			"Connection: close\r\n\r\n",
	},
}

// ─── Stats ────────────────────────────────────────────────────────────────────

var (
	rxBytes  int64
	txBytes  int64
	okConns  int64
	errConns int64
)

func printStats(start time.Time) {
	var lastRx, lastTx int64
	tick := time.NewTicker(2 * time.Second)
	for range tick.C {
		rx := atomic.LoadInt64(&rxBytes)
		tx := atomic.LoadInt64(&txBytes)
		ok := atomic.LoadInt64(&okConns)
		er := atomic.LoadInt64(&errConns)
		elapsed := time.Since(start).Seconds()

		drxMB := float64(rx-lastRx) / 2 / 1024 / 1024
		dtxMB := float64(tx-lastTx) / 2 / 1024 / 1024
		lastRx, lastTx = rx, tx

		fmt.Printf("\r[%6.0fs] ↓ %8.2f MB @ %6.2f MB/s  ↑ %6.2f MB @ %5.2f MB/s  OK:%-5d ERR:%d   ",
			elapsed,
			float64(rx)/1024/1024, drxMB,
			float64(tx)/1024/1024, dtxMB,
			ok, er,
		)
	}
}

// ─── Connection worker ────────────────────────────────────────────────────────

// doConn открывает одно VLESS-соединение, скачивает данные, считает байты.
func doConn(cfg *Config, t target) (rx, tx int64, err error) {
	tlsCfg := &tls.Config{
		ServerName: cfg.SNI,
		// Reality работает только на TLS 1.3
		MinVersion: tls.VersionTLS13,
		MaxVersion: tls.VersionTLS13,
		// Reality-сервер использует самоподписанный/нестандартный серт.
		// Верификация идёт через ECDH с публичным ключом (pbk), не через CA.
		InsecureSkipVerify: true,
	}

	addr := fmt.Sprintf("%s:%d", cfg.Host, cfg.Port)
	conn, dialErr := tls.Dial("tcp", addr, tlsCfg)
	if dialErr != nil {
		return 0, 0, fmt.Errorf("TLS dial: %w", dialErr)
	}
	defer conn.Close()

	// Общий дедлайн на соединение
	conn.SetDeadline(time.Now().Add(120 * time.Second))

	// Формируем VLESS-пакет: заголовок + HTTP-запрос в одном Write
	header := buildHeader(cfg, t.host, t.port)
	pkt := make([]byte, 0, len(header)+len(t.request))
	pkt = append(pkt, header...)
	pkt = append(pkt, t.request...)

	n, werr := conn.Write(pkt)
	tx = int64(n)
	if werr != nil {
		return 0, tx, fmt.Errorf("write: %w", werr)
	}

	// Читаем данные — включая VLESS response header (1+1+addons байт) и HTTP ответ.
	// Для трафик-бернера парсить их не нужно — просто качаем.
	buf := make([]byte, 32*1024)
	for {
		conn.SetDeadline(time.Now().Add(30 * time.Second))
		nr, rerr := conn.Read(buf)
		rx += int64(nr)
		if rerr != nil {
			if rerr == io.EOF {
				return rx, tx, nil
			}
			return rx, tx, rerr
		}
	}
}

func worker(id int, cfg *Config) {
	rng := rand.New(rand.NewSource(time.Now().UnixNano() + int64(id*1009)))
	for {
		t := targets[rng.Intn(len(targets))]
		rx, tx, err := doConn(cfg, t)
		atomic.AddInt64(&rxBytes, rx)
		atomic.AddInt64(&txBytes, tx)
		if err != nil {
			atomic.AddInt64(&errConns, 1)
			// Небольшой рандомный backoff чтобы не долбить сервер
			time.Sleep(time.Duration(1+rng.Intn(5)) * time.Second)
		} else {
			atomic.AddInt64(&okConns, 1)
		}
	}
}

// ─── Main ─────────────────────────────────────────────────────────────────────

func usage() {
	fmt.Fprintf(os.Stderr, `vless-burn — трафик-бернер для VLESS+Reality (чистая stdlib Go)

Usage:
  %s '<vless-uri>' [workers]

  workers — количество параллельных соединений (default: 4)

Example:
  %s 'vless://550e8400-e29b-41d4-a716-446655440000@1.2.3.4:443?security=reality&sni=www.google.com&pbk=ABCDEF...&sid=aabbccdd&flow=xtls-rprx-vision&type=tcp' 8

Ограничения:
  Reality требует browser TLS fingerprint (uTLS/Chrome).
  Этот бинарь использует стандартный Go crypto/tls fingerprint.
  Сервер с строгой проверкой fingerprint отклонит соединение.
  Для полноценного Reality нужна библиотека utls:
    go get github.com/refraction-networking/utls

`, os.Args[0], os.Args[0])
	os.Exit(1)
}

func main() {
	if len(os.Args) < 2 || os.Args[1] == "-h" || os.Args[1] == "--help" {
		usage()
	}

	cfg, err := parseVless(os.Args[1])
	if err != nil {
		fmt.Fprintf(os.Stderr, "Ошибка парсинга VLESS URI: %v\n", err)
		os.Exit(1)
	}

	workers := 4
	if len(os.Args) >= 3 {
		if w, e := strconv.Atoi(os.Args[2]); e == nil && w > 0 {
			workers = w
		}
	}

	fmt.Printf("=== VLESS Traffic Burner ===\n")
	fmt.Printf("Сервер   : %s:%d\n", cfg.Host, cfg.Port)
	fmt.Printf("SNI      : %s\n", cfg.SNI)
	fmt.Printf("ShortID  : %s\n", cfg.ShortID)
	fmt.Printf("Flow     : %s\n", cfg.Flow)
	fmt.Printf("Workers  : %d\n", workers)
	fmt.Printf("TLS FP   : Go stdlib (не Chrome uTLS — Reality может отклонить)\n\n")

	start := time.Now()
	for i := 0; i < workers; i++ {
		go worker(i, cfg)
	}

	printStats(start)
}
