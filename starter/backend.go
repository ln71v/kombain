package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

const kbURL = "https://raw.githubusercontent.com/ln71v/kombain/main/kombain.sh"

// Команда и протокол установки взяты из исходного main.go.
const installCommand = "command -v curl >/dev/null || { apt-get update -qq && apt-get install -y -qq curl >/dev/null; }; " +
	"read -r KB_BOT_TOKEN; export KB_BOT_TOKEN; " +
	"curl -fsSL " + kbURL + " -o /tmp/kombain-start.sh && bash /tmp/kombain-start.sh cli bot install"

const ownerCommand = "bash /opt/kombain/src/kombain.sh cli bot owner"

// Telegram-прокси: для тех, у кого Telegram без VPN не грузится, — иначе до бота не дойти.
// Ставим «Личные ссылки» (telemt): установщик получает ссылку admin, потом в боте раздаёшь свои ссылки людям.
const proxyCommand = "command -v curl >/dev/null || { apt-get update -qq && apt-get install -y -qq curl >/dev/null; }; " +
	"curl -fsSL " + kbURL + " -o /tmp/kombain-start.sh && bash /tmp/kombain-start.sh cli tgusers exe"

var (
	proxyTGPattern  = regexp.MustCompile(`^tg://proxy\?server=[0-9.]{7,15}&port=[0-9]{2,5}&secret=ee[0-9a-f]{20,200}$`)
	proxyWebPattern = regexp.MustCompile(`^https://t\.me/proxy\?server=[0-9.]{7,15}&port=[0-9]{2,5}&secret=ee[0-9a-f]{20,200}$`)
	base64Pattern   = regexp.MustCompile(`^[A-Za-z0-9+/]+={0,2}$`)
)

type Snapshot struct {
	Phase       string `json:"phase"`
	Error       string `json:"error"`
	Fingerprint string `json:"fingerprint"`
	Network     string `json:"network"`
	Log         string `json:"log"`
	Bot         string `json:"bot"`
	Code        string `json:"code"`
	Step        int    `json:"step"`
	ProxyTG     string `json:"proxyTG"`
	ProxyWeb    string `json:"proxyWeb"`
	ProxyQR     string `json:"proxyQR"`
	ErrKind     string `json:"errKind"` // "noconnect" — нет связи (порт 22); "hostchanged" — ключ сервера сменился
	NewHost     bool   `json:"newHost"` // первый вход на этот сервер: ключ запомнен молча
}

type installer struct {
	mu         sync.Mutex
	state      Snapshot
	client     *ssh.Client
	busy       bool
	closed     bool
	generation uint64
	known      *knownHosts
	pendHost   string // сервер со сменившимся ключом — ждёт кнопки «Я переустановил сервер»
	pendFP     string
	// Данные входа — только в памяти программы, до её закрытия. Нужны, чтобы тихо
	// переподключиться, если связь оборвалась (на телефоне — пока человек в Telegram).
	// На диск и в журнал не попадают.
	host, user, pass string
	signer           ssh.Signer
}

func newInstaller() *installer {
	return &installer{state: Snapshot{Phase: "login"}, known: newKnownHosts(knownHostsPath())}
}
func (a *installer) snapshot() Snapshot { a.mu.Lock(); defer a.mu.Unlock(); return a.state }
func (a *installer) close() {
	a.mu.Lock()
	a.closed = true
	a.generation++
	c := a.client
	a.client = nil
	a.pass = ""
	a.signer = nil
	a.mu.Unlock()
	if c != nil {
		_ = c.Close()
	}
}
func (a *installer) update(g uint64, f func(*Snapshot)) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || a.generation != g {
		return false
	}
	f(&a.state)
	return true
}
func (a *installer) finish(g uint64, phase, message string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || a.generation != g {
		return
	}
	a.busy = false
	a.state.Phase = phase
	a.state.Error = message
}

func (a *installer) login(host, user, pass string) error {
	return a.loginWithSigner(host, user, pass, nil)
}

func (a *installer) loginKey(host, user, keyPath, passphrase string) error {
	keyPath = strings.TrimSpace(keyPath)
	if keyPath == "" {
		return errors.New("Укажи путь к файлу SSH-ключа.")
	}
	data, err := os.ReadFile(keyPath)
	if err != nil {
		return errors.New("Не удалось прочитать файл SSH-ключа.")
	}
	defer clear(data)
	var signer ssh.Signer
	if passphrase == "" {
		signer, err = ssh.ParsePrivateKey(data)
	} else {
		signer, err = ssh.ParsePrivateKeyWithPassphrase(data, []byte(passphrase))
	}
	if err != nil {
		return errors.New("Не удалось открыть SSH-ключ. Проверь файл и пароль ключа.")
	}
	return a.loginWithSigner(host, user, "", signer)
}

func (a *installer) loginWithSigner(host, user, pass string, signer ssh.Signer) error {
	host = strings.TrimSpace(host)
	user = strings.TrimSpace(user)
	if user == "" {
		user = "root"
	}
	// IP-адрес, как в форме; IPv6 тоже поддерживается.
	// Можно «IP» или «IP:порт» — у кого провайдер режет 22-й.
	if h, port, err := net.SplitHostPort(host); err == nil && net.ParseIP(h) != nil {
		if n, e := strconv.Atoi(port); e != nil || n < 1 || n > 65535 {
			return errors.New("Порт — число от 1 до 65535. Пример: 203.0.113.10:49222")
		}
		host = net.JoinHostPort(h, port)
	} else if net.ParseIP(strings.Trim(host, "[]")) != nil {
		host = net.JoinHostPort(strings.Trim(host, "[]"), "22")
	} else {
		return errors.New("Введи IP сервера, который прислал хостер.")
	}
	if pass == "" && signer == nil {
		return errors.New("Введи пароль от сервера.")
	}
	a.mu.Lock()
	if a.closed || a.busy {
		a.mu.Unlock()
		return errors.New("Подожди, выполняю предыдущий шаг.")
	}
	old := a.client
	a.client = nil
	a.generation++
	g := a.generation
	a.busy = true
	a.state = Snapshot{Phase: "connecting"}
	a.host, a.user, a.pass, a.signer = "", "", "", nil // новый вход — старые данные забываем
	a.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
	go func() {
		var hk *hostKeyErr
		c, err := connectWithSigner(host, user, pass, signer, func(fp string) error {
			a.update(g, func(s *Snapshot) { s.Fingerprint = fp })
			switch saved := a.known.get(host); saved {
			case fp:
				return nil
			case "":
				// Первый вход: сверить человеку не с чем — запоминаем молча.
				// Громко — только если ключ потом сменится.
				_ = a.known.set(host, fp)
				a.update(g, func(s *Snapshot) { s.NewHost = true })
				return nil
			default:
				hk = &hostKeyErr{kind: "hostchanged", fp: fp}
			}
			return hk // обрыв до входа: пароль не уходит
		})
		if err != nil && hk != nil {
			a.mu.Lock()
			if !a.closed && a.generation == g {
				a.pendHost, a.pendFP = host, hk.fp
			}
			a.mu.Unlock()
			msg := "⚠️ Сервер выглядит не так, как в прошлый раз. Пароль НЕ отправлен.\n" +
				"Так бывает, если ты переустановил сервер у хостера — тогда жми кнопку ниже.\n" +
				"Если не переустанавливал — не входи: кто-то может подменять связь. Переключи интернет (Wi-Fi или мобильный) и попробуй снова."
			a.update(g, func(s *Snapshot) { s.ErrKind = hk.kind })
			a.finish(g, "login", msg)
			return
		}
		if err != nil {
			var nerr net.Error
			msg := "Не получилось зайти на сервер. Проверь параметры SSH и попробуй ещё раз."
			switch {
			case strings.Contains(err.Error(), "unable to authenticate"):
				msg = "Неверные данные SSH. Проверь пароль или ключ."
			case errors.As(err, &nerr) || strings.Contains(err.Error(), "connect"):
				msg = "Сервер не отвечает."
				a.update(g, func(s *Snapshot) { s.ErrKind = "noconnect" })
			}
			a.finish(g, "login", msg)
			return
		}
		if id, _ := run(c, "id -u", "", nil); id != "0" {
			_ = c.Close()
			a.finish(g, "login", "Нужен логин root (полный доступ). Возьми его у хостера в панели сервера.")
			return
		}
		org, _ := run(c, "curl -4 -fs --max-time 8 ipinfo.io/org || true", "", nil)
		a.mu.Lock()
		if a.closed || a.generation != g {
			a.mu.Unlock()
			_ = c.Close()
			return
		}
		a.client = c
		a.host, a.user, a.pass, a.signer = host, user, pass, signer
		a.busy = false
		a.state.Phase = "telegram"
		a.state.Network = org
		a.state.Step = 1
		a.mu.Unlock()
	}()
	return nil
}

// trustHost — человек подтвердил ключ сервера: запомнить его и пускать дальше.
func (a *installer) trustHost() error {
	a.mu.Lock()
	host, fp := a.pendHost, a.pendFP
	a.pendHost, a.pendFP = "", ""
	busy := a.busy
	if !busy && host != "" {
		a.state.Error, a.state.ErrKind = "", ""
	}
	a.mu.Unlock()
	if busy {
		return errors.New("Подожди, выполняю предыдущий шаг.")
	}
	if host == "" || fp == "" {
		return errors.New("Нечего подтверждать — нажми «Подключиться» ещё раз.")
	}
	return a.known.set(host, fp)
}

// connect — check решает по отпечатку ключа, можно ли входить (nil — можно).
// Проверка идёт до входа, поэтому на неподтверждённый сервер пароль не уходит.
func connect(host, user, pass string, check func(fp string) error) (*ssh.Client, error) {
	return connectWithSigner(host, user, pass, nil, check)
}

func connectWithSigner(host, user, pass string, signer ssh.Signer, check func(fp string) error) (*ssh.Client, error) {
	if _, _, err := net.SplitHostPort(host); err != nil {
		host = net.JoinHostPort(host, "22")
	}
	auth := []ssh.AuthMethod{
		ssh.Password(pass),
		ssh.KeyboardInteractive(func(_, _ string, q []string, _ []bool) ([]string, error) {
			ans := make([]string, len(q))
			for i := range ans {
				ans[i] = pass
			}
			return ans, nil
		}),
	}
	if signer != nil {
		auth = []ssh.AuthMethod{ssh.PublicKeys(signer)}
	}
	cfg := &ssh.ClientConfig{
		User:            user,
		Auth:            auth,
		HostKeyCallback: func(_ string, _ net.Addr, k ssh.PublicKey) error { return check(ssh.FingerprintSHA256(k)) },
		Timeout:         20 * time.Second,
	}
	// Тот же SSH-протокол; deadline ограничивает также зависшее рукопожатие.
	conn, err := net.DialTimeout("tcp", host, cfg.Timeout)
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Now().Add(cfg.Timeout))
	cc, chans, reqs, err := ssh.NewClientConn(conn, host, cfg)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	c := ssh.NewClient(cc, chans, reqs)
	go keepAlive(c)
	return c, nil
}

// keepAlive проверяет связь каждые 15 секунд. Сервер не ответил дважды подряд —
// закрываем соединение: зависшая команда вернёт ошибку, и окно предложит повторить,
// а не будет висеть вечно.
func keepAlive(c *ssh.Client) {
	misses := 0
	for {
		time.Sleep(15 * time.Second)
		done := make(chan error, 1)
		go func() { _, _, err := c.SendRequest("keepalive@openssh.com", true, nil); done <- err }()
		select {
		case err := <-done:
			if err != nil {
				return // соединение уже закрыто
			}
			misses = 0
		case <-time.After(15 * time.Second):
			misses++
			if misses >= 2 {
				_ = c.Close()
				return
			}
		}
	}
}

// runTimeout — как run, но не дольше limit: потом сессия закрывается.
func runTimeout(c *ssh.Client, cmd string, log io.Writer, limit time.Duration) (string, error) {
	type res struct {
		out string
		err error
	}
	ch := make(chan res, 1)
	go func() { o, e := run(c, cmd, "", log); ch <- res{o, e} }()
	select {
	case r := <-ch:
		return r.out, r.err
	case <-time.After(limit):
		_ = c.Close()
		return "", errors.New("timeout")
	}
}

// stdout остаётся протоколом JSON, stderr — раскрываемым журналом.
func run(c *ssh.Client, cmd, stdin string, log io.Writer) (string, error) {
	if c == nil {
		return "", errLost
	}
	s, err := c.NewSession()
	if err != nil {
		return "", err
	}
	defer s.Close()
	var out bytes.Buffer
	s.Stdout = &out
	s.Stderr = io.Discard
	if log != nil {
		s.Stderr = log
	}
	if stdin != "" {
		s.Stdin = strings.NewReader(stdin)
	}
	err = s.Run(cmd)
	return strings.TrimSpace(out.String()), err
}
func lastLine(s string) string { l := strings.Split(strings.TrimSpace(s), "\n"); return l[len(l)-1] }

var tokenPattern = regexp.MustCompile(`[0-9]+:[A-Za-z0-9_-]+`)

// Буфер до конца строки предотвращает утечку токена, разделённого на пакеты SSH.
// Ограничиваем и строки, и весь журнал. Он хранится только в памяти.
type safeLog struct {
	mu      sync.Mutex
	pending []byte
	secret  string
	emit    func(string)
}

func (w *safeLog) Write(b []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.pending = append(w.pending, b...)
	for {
		i := bytes.IndexByte(w.pending, '\n')
		if i < 0 {
			break
		}
		w.line(w.pending[:i+1])
		w.pending = w.pending[i+1:]
	}
	if len(w.pending) > 16384 {
		w.pending = nil
		w.emit("[Слишком длинная строка журнала скрыта]\n")
	}
	return len(b), nil
}
func (w *safeLog) line(b []byte) {
	s := strings.ToValidUTF8(string(b), "�")
	if w.secret != "" {
		s = strings.ReplaceAll(s, w.secret, "[токен скрыт]")
	}
	s = tokenPattern.ReplaceAllString(s, "[токен скрыт]")
	w.emit(s)
}
func (w *safeLog) flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.pending) > 0 {
		w.line(w.pending)
		w.pending = nil
	}
	w.secret = ""
}

func (a *installer) install(token string) error {
	token = strings.TrimSpace(token)
	// Проверка как в исходнике; перевод строки запрещён, чтобы stdin содержал один токен.
	if !strings.Contains(token, ":") || strings.ContainsAny(token, "\r\n\x00") {
		return errors.New("Это не токен. Скопируй длинную строку у @BotFather.")
	}
	a.mu.Lock()
	if a.closed || a.busy {
		a.mu.Unlock()
		return errors.New("Подожди, выполняю предыдущий шаг.")
	}
	if a.client == nil && a.pass == "" && a.signer == nil {
		a.mu.Unlock()
		return errors.New("Сначала войди на сервер.")
	}
	g := a.generation
	a.busy = true
	a.state.Phase = "installing"
	a.state.Error = ""
	a.state.Log = ""
	a.state.Step = 1
	a.mu.Unlock()
	go func() {
		log := &safeLog{secret: token, emit: func(t string) {
			a.update(g, func(s *Snapshot) {
				s.Log += t
				r := []rune(s.Log)
				if len(r) > 32000 {
					s.Log = string(r[len(r)-32000:])
				}
			})
		}}
		note := func(t string) { log.Write([]byte("· " + t + "\n")) }
		c, err := a.alive(g, note)
		if err != nil {
			token = ""
			a.finish(g, "install-error", err.Error())
			return
		}
		out, err := run(c, installCommand, token+"\n", log)
		log.flush()
		token = ""
		var info struct {
			Bot  string `json:"bot"`
			Code string `json:"code"`
		}
		if err != nil || json.Unmarshal([]byte(lastLine(out)), &info) != nil || !regexp.MustCompile(`^[0-9]{6}$`).MatchString(info.Code) || info.Bot == "" {
			msg := "Не встало."
			if isClosed(c) {
				msg = errLost.Error()
				a.mu.Lock()
				if a.client == c {
					a.client = nil
				}
				a.mu.Unlock()
			} else if r := reason(a.snapshot().Log); r != "" {
				msg = "Не встало: " + r
			}
			a.finish(g, "install-error", msg)
			return
		}
		if !a.update(g, func(s *Snapshot) { s.Step = 2; s.Phase = "launching" }) {
			return
		}
		// install уже запускает бота. Дополнительную команду запуска не добавляем.
		if !a.update(g, func(s *Snapshot) {
			s.Step = 3
			s.Bot = strings.TrimPrefix(info.Bot, "@")
			s.Code = info.Code
			s.Phase = "waiting"
		}) {
			return
		}
		a.waitOwner(c, g)
	}()
	return nil
}
func (a *installer) waitOwner(c *ssh.Client, g uint64) {
	for deadline := time.Now().Add(30 * time.Minute); time.Now().Before(deadline); {
		a.mu.Lock()
		alive := !a.closed && a.generation == g
		a.mu.Unlock()
		if !alive {
			return
		}
		nc, e := a.alive(g, nil)
		if e != nil {
			a.finish(g, "wait-error", "Связь с сервером оборвалась. Код сохранился на сервере — отправь его боту, потом нажми «Проверить ещё раз».")
			return
		}
		c = nc
		owner, err := run(c, ownerCommand, "", nil)
		if err == nil && owner != "" && owner != "0" {
			a.finish(g, "done", "")
			return
		}
		if err != nil {
			a.finish(g, "wait-error", "Связь с сервером прервалась. Код сохранился на сервере — отправь его боту, потом нажми «Проверить ещё раз».")
			return
		}
		time.Sleep(3 * time.Second)
	}
	a.finish(g, "timeout", "Код пока не пришёл. Отправь его боту, когда будет удобно, или попробуй проверить ещё раз.")
}
func (a *installer) retryWait() error {
	a.mu.Lock()
	if a.closed || a.busy {
		a.mu.Unlock()
		return errors.New("Подожди, проверяю код.")
	}
	if (a.client == nil && a.pass == "" && a.signer == nil) || a.state.Code == "" {
		a.mu.Unlock()
		return errors.New("Сначала подключись к серверу.")
	}
	c, g := a.client, a.generation
	a.busy = true
	a.state.Phase = "waiting"
	a.state.Error = ""
	a.mu.Unlock()
	go a.waitOwner(c, g)
	return nil
}

// Ставит Telegram-прокси на сервер. Можно жать повторно: модуль на сервере
// при уже стоящем прокси ничего не меняет и просто отдаёт ссылку.
func (a *installer) installProxy() error {
	a.mu.Lock()
	if a.closed || a.busy {
		a.mu.Unlock()
		return errors.New("Подожди, выполняю предыдущий шаг.")
	}
	if a.client == nil && a.pass == "" && a.signer == nil {
		a.mu.Unlock()
		return errors.New("Сначала войди на сервер.")
	}
	g := a.generation
	a.busy = true
	a.state.Phase = "proxy-installing"
	a.state.Error = ""
	a.state.Log = ""
	a.mu.Unlock()
	go func() {
		log := &safeLog{emit: func(t string) {
			a.update(g, func(s *Snapshot) {
				s.Log += t
				r := []rune(s.Log)
				if len(r) > 32000 {
					s.Log = string(r[len(r)-32000:])
				}
			})
		}}
		note := func(f string, v ...interface{}) { log.Write([]byte("· " + fmt.Sprintf(f, v...) + "\n")) }
		c, cerr := a.alive(g, func(t string) { note("%s", t) })
		if cerr != nil {
			log.flush()
			a.finish(g, "proxy-error", cerr.Error())
			return
		}
		note("Отправляю команду на сервер")
		stop := make(chan struct{})
		go func() { // раз в 20 секунд — «жива, жду», чтобы было видно, что программа не зависла
			start := time.Now()
			for {
				select {
				case <-stop:
					return
				case <-time.After(20 * time.Second):
					note("Жду ответ сервера, прошло %d с", int(time.Since(start).Seconds()))
				}
			}
		}()
		out, err := runTimeout(c, proxyCommand, log, 10*time.Minute)
		close(stop)
		if err != nil {
			note("Сервер закончил с ошибкой: %v", err)
		} else {
			note("Сервер ответил, разбираю ответ")
		}
		log.flush()
		tg, web, qr, ok := parseProxy(lastLine(out))
		if err != nil || !ok {
			msg := "Прокси не встал. Можно попробовать ещё раз."
			if r := reason(a.snapshot().Log); r != "" && err == nil {
				msg = "Прокси не встал: " + r
			}
			if isClosed(c) {
				msg = errLost.Error()
				a.mu.Lock()
				if a.client == c {
					a.client = nil
				}
				a.mu.Unlock()
			}
			a.finish(g, "proxy-error", msg)
			return
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.closed || a.generation != g {
			return
		}
		a.busy = false
		a.state.Phase = "proxy-ready"
		a.state.ProxyTG, a.state.ProxyWeb, a.state.ProxyQR = tg, web, qr
	}()
	return nil
}

// parseProxy проверяет ответ сервера: только ссылки нужного вида и картинка base64.
func parseProxy(line string) (tg, web, qr string, ok bool) {
	var p struct {
		TG  string `json:"tg"`
		Web string `json:"web"`
		QR  string `json:"qr"`
	}
	if json.Unmarshal([]byte(line), &p) != nil || !proxyTGPattern.MatchString(p.TG) || !proxyWebPattern.MatchString(p.Web) {
		return "", "", "", false
	}
	// QR необязателен: без него остаётся ссылка.
	if len(p.QR) > 300000 || !base64Pattern.MatchString(p.QR) {
		p.QR = ""
	}
	return p.TG, p.Web, p.QR, true
}

// proxyLink отдаёт проверенную tg://-ссылку для открытия в Telegram на этом компьютере.
func (a *installer) proxyLink() (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !proxyTGPattern.MatchString(a.state.ProxyTG) {
		return "", errors.New("Сначала поставь прокси.")
	}
	return a.state.ProxyTG, nil
}

// isClosed — живо ли ещё соединение.
func isClosed(c *ssh.Client) bool {
	done := make(chan error, 1)
	go func() { _, _, err := c.SendRequest("keepalive@openssh.com", true, nil); done <- err }()
	select {
	case err := <-done:
		return err != nil
	case <-time.After(10 * time.Second):
		_ = c.Close()
		return true
	}
}

// needLogin — соединение оборвалось, нужен повторный вход.
func (a *installer) needLogin() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.client == nil && a.pass == "" && a.signer == nil
}

// alive — соединение для следующего шага. Оборвалось — тихо входим заново с теми же
// данными (пароль в памяти). Ключ сервера обязан совпасть с запомненным, иначе пароль не уходит.
func (a *installer) alive(g uint64, note func(string)) (*ssh.Client, error) {
	a.mu.Lock()
	c, host, user, pass, signer := a.client, a.host, a.user, a.pass, a.signer
	a.mu.Unlock()
	if c != nil && !isClosed(c) {
		return c, nil
	}
	if host == "" || (pass == "" && signer == nil) {
		return nil, errLost
	}
	if note != nil {
		note("Связь с сервером оборвалась — подключаюсь заново")
	}
	var nc *ssh.Client
	var err error
	for try := 0; try < 3; try++ {
		nc, err = connectWithSigner(host, user, pass, signer, func(fp string) error {
			if a.known.get(host) == fp {
				return nil
			}
			return &hostKeyErr{kind: "hostchanged", fp: fp}
		})
		if err == nil {
			break
		}
		time.Sleep(3 * time.Second)
	}
	pass = ""
	if err != nil {
		a.mu.Lock()
		if a.client == c {
			a.client = nil
		}
		a.mu.Unlock()
		return nil, errLost
	}
	a.mu.Lock()
	if a.closed || a.generation != g {
		a.mu.Unlock()
		_ = nc.Close()
		return nil, errLost
	}
	old := a.client
	a.client = nc
	a.mu.Unlock()
	if old != nil && old != nc {
		_ = old.Close()
	}
	if note != nil {
		note("Подключился заново, продолжаю")
	}
	return nc, nil
}

var errLost = errors.New("Связь с сервером оборвалась. Нажми «Попробовать ещё раз» и введи пароль заново.")

var ansiPattern = regexp.MustCompile(`\x1b\[[0-9;]*m`)

// reason — последняя осмысленная строка журнала сервера: её и показываем человеку.
func reason(log string) string {
	lines := strings.Split(ansiPattern.ReplaceAllString(log, ""), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		l := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(lines[i]), "✖!·▶ "))
		if l == "" || strings.HasPrefix(l, "Жду ответ сервера") {
			continue
		}
		if r := []rune(l); len(r) > 200 {
			l = string(r[:200]) + "…"
		}
		return l
	}
	return ""
}
