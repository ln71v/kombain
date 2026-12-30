package main

import (
	"bufio"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func TestSafeLogSplitSecret(t *testing.T) {
	const token = "1234567890:AAH_super_secret"
	var result strings.Builder
	w := &safeLog{secret: token, emit: func(s string) { result.WriteString(s) }}
	chunks := []string{"begin\n12345", "67890:AAH_", "super_secret\nURL /bot1234567890:OTHER_SECRET/getMe\n", "done"}
	for _, s := range chunks {
		if n, err := w.Write([]byte(s)); err != nil || n != len(s) {
			t.Fatal(n, err)
		}
	}
	w.flush()
	got := result.String()
	if strings.Contains(got, token) || strings.Contains(got, "OTHER_SECRET") {
		t.Fatal("secret leaked")
	}
	if !strings.Contains(got, "begin\n") || !strings.Contains(got, "done") || strings.Count(got, "[токен скрыт]") != 2 {
		t.Fatalf("unexpected log: %q", got)
	}
}

func TestSSHInstallerProtocol(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	config := &ssh.ServerConfig{PasswordCallback: func(meta ssh.ConnMetadata, p []byte) (*ssh.Permissions, error) {
		if meta.User() != "root" || string(p) != "test-pass" {
			return nil, fmt.Errorf("bad credentials")
		}
		return nil, nil
	}}
	config.AddHostKey(signer)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	tokens := make(chan string, 1)
	commands := make(chan string, 4)
	go func() {
		conn, e := listener.Accept()
		if e != nil {
			return
		}
		server, chans, reqs, e := ssh.NewServerConn(conn, config)
		if e != nil {
			return
		}
		defer server.Close()
		go ssh.DiscardRequests(reqs)
		for ch := range chans {
			channel, requests, e := ch.Accept()
			if e != nil {
				return
			}
			go func() {
				defer channel.Close()
				for req := range requests {
					if req.Type != "exec" {
						_ = req.Reply(false, nil)
						continue
					}
					var payload struct{ Command string }
					if ssh.Unmarshal(req.Payload, &payload) != nil {
						return
					}
					commands <- payload.Command
					_ = req.Reply(true, nil)
					switch payload.Command {
					case installCommand:
						token, _ := bufio.NewReader(channel).ReadString('\n')
						tokens <- token
						fmt.Fprintln(channel.Stderr(), "install log", strings.TrimSpace(token))
						fmt.Fprintln(channel, `{"bot":"test_kombain_bot","code":"012345"}`)
					case ownerCommand:
						fmt.Fprintln(channel, "12345")
					case proxyCommand:
						for i := 0; i < 50; i++ {
							fmt.Fprintln(channel.Stderr(), "▶ Ставлю пакеты: qrencode", i)
						}
						_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{1}))
						return
					}
					_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
					return
				}
			}()
		}
	}()
	fp := ""
	client, err := connect(listener.Addr().String(), "root", "test-pass", func(s string) error { fp = s; return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if fp != ssh.FingerprintSHA256(signer.PublicKey()) {
		t.Fatal("fingerprint not preserved")
	}
	a := newInstaller()
	a.client = client
	a.state.Phase = "token"
	defer a.close()
	const token = "1234567890:AAH_test_token"
	if err = a.install(token); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && a.snapshot().Phase != "done" {
		time.Sleep(10 * time.Millisecond)
	}
	s := a.snapshot()
	if s.Phase != "done" || s.Code != "012345" || s.Bot != "test_kombain_bot" || s.Step != 3 {
		t.Fatalf("bad state: %+v", s)
	}
	if strings.Contains(s.Log, token) {
		t.Fatal("token in UI log")
	}
	select {
	case sent := <-tokens:
		if sent != token+"\n" {
			t.Fatal("stdin changed")
		}
	default:
		t.Fatal("no stdin received")
	}
	first, second := <-commands, <-commands
	if first != installCommand || second != ownerCommand || strings.Contains(first, token) {
		t.Fatal("command protocol changed")
	}
	data, _ := json.Marshal(s)
	if strings.Contains(string(data), token) || strings.Contains(string(data), "test-pass") {
		t.Fatal("secret stored in snapshot")
	}
}

func TestInputsAndClosedState(t *testing.T) {
	a := newInstaller()
	if a.login("not-an-ip", "root", "test") == nil {
		t.Fatal("bad IP accepted")
	}
	if a.install("missing-colon") == nil {
		t.Fatal("bad token accepted")
	}
	if a.install("123:token\nextra") == nil {
		t.Fatal("multiline token accepted")
	}
	a.close()
	if a.login("127.0.0.1", "root", "test") == nil {
		t.Fatal("closed installer accepted login")
	}
	if a.update(0, func(s *Snapshot) { s.Code = "123456" }) {
		t.Fatal("stale state accepted")
	}
}

func TestParseProxy(t *testing.T) {
	sec := "ee" + strings.Repeat("ab", 20)
	good := `{"tg":"tg://proxy?server=203.0.113.10&port=9443&secret=` + sec + `","web":"https://t.me/proxy?server=203.0.113.10&port=9443&secret=` + sec + `","qr":"PHN2Zz4="}`
	tg, web, qr, ok := parseProxy(good)
	if !ok || !strings.HasPrefix(tg, "tg://") || !strings.HasPrefix(web, "https://t.me/") || qr != "PHN2Zz4=" {
		t.Fatalf("хороший ответ не принят: %v %q %q %q", ok, tg, web, qr)
	}
	bad := []string{
		``, `не json`,
		`{"tg":"tg://proxy?server=1.2.3.4&port=9443&secret=` + sec + `&x=1","web":"https://t.me/proxy?server=1.2.3.4&port=9443&secret=` + sec + `"}`,
		`{"tg":"javascript:alert(1)","web":"https://t.me/proxy?server=1.2.3.4&port=9443&secret=` + sec + `"}`,
		`{"tg":"tg://proxy?server=1.2.3.4&port=9443&secret=` + sec + `","web":"https://evil.com/proxy?server=1.2.3.4&port=9443&secret=` + sec + `"}`,
	}
	for _, b := range bad {
		if _, _, _, ok := parseProxy(b); ok {
			t.Fatalf("плохой ответ принят: %s", b)
		}
	}
	// битая картинка не мешает ссылке
	if _, _, qr, ok := parseProxy(strings.Replace(good, `"PHN2Zz4="`, `"<svg onload=x>"`, 1)); !ok || qr != "" {
		t.Fatal("битая картинка должна отбрасываться, ссылка — оставаться")
	}
}

func TestProxyErrorFinishes(t *testing.T) {
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, _ := ssh.NewSignerFromKey(priv)
	config := &ssh.ServerConfig{NoClientAuth: true}
	config.AddHostKey(signer)
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	defer l.Close()
	go func() {
		conn, e := l.Accept()
		if e != nil {
			return
		}
		_, chans, reqs, e := ssh.NewServerConn(conn, config)
		if e != nil {
			return
		}
		go ssh.DiscardRequests(reqs)
		for ch := range chans {
			channel, requests, _ := ch.Accept()
			go func() {
				defer channel.Close()
				for req := range requests {
					_ = req.Reply(req.Type == "exec", nil)
					if req.Type != "exec" {
						continue
					}
					for i := 0; i < 50; i++ {
						fmt.Fprintln(channel.Stderr(), "▶ строка", i)
					}
					_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{1}))
					return
				}
			}()
		}
	}()
	c, err := connect(l.Addr().String(), "root", "x", func(string) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	a := newInstaller()
	a.client = c
	defer a.close()
	if err := a.installProxy(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && a.snapshot().Phase == "proxy-installing" {
		time.Sleep(10 * time.Millisecond)
	}
	s := a.snapshot()
	if s.Phase != "proxy-error" || !strings.Contains(s.Log, "строка 49") {
		t.Fatalf("окно не узнало об ошибке: %s / %q", s.Phase, s.Log)
	}
}

func TestLoginHostWithPort(t *testing.T) {
	for _, bad := range []string{"1.2.3.4:0", "1.2.3.4:70000", "1.2.3.4:abc", "host.ru"} {
		a := newInstaller()
		if a.login(bad, "root", "x") == nil {
			t.Fatalf("плохой адрес принят: %s", bad)
		}
	}
}

// Новый или подменённый сервер не получает пароль, пока человек не подтвердит ключ.
func TestHostKeyPinning(t *testing.T) {
	newServer := func(passSeen chan<- string) (string, func()) {
		_, priv, _ := ed25519.GenerateKey(rand.Reader)
		signer, _ := ssh.NewSignerFromKey(priv)
		config := &ssh.ServerConfig{PasswordCallback: func(_ ssh.ConnMetadata, p []byte) (*ssh.Permissions, error) {
			passSeen <- string(p)
			return nil, fmt.Errorf("stop here")
		}}
		config.AddHostKey(signer)
		l, _ := net.Listen("tcp", "127.0.0.1:0")
		go func() {
			for {
				conn, e := l.Accept()
				if e != nil {
					return
				}
				go func() { _, _, _, _ = ssh.NewServerConn(conn, config) }()
			}
		}()
		return l.Addr().String(), func() { l.Close() }
	}
	wait := func(a *installer) Snapshot {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if s := a.snapshot(); s.Phase == "login" {
				return s
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("login не закончился")
		return Snapshot{}
	}
	seen := make(chan string, 10)
	addr, stop := newServer(seen)
	a := newInstaller()
	a.known = newKnownHosts(t.TempDir() + "/kh.json")
	defer a.close()

	if err := a.login(addr, "root", "secret-pass"); err != nil {
		t.Fatal(err)
	}
	// Первый вход: ключ запоминается молча, без вопроса, пароль уходит.
	if s := wait(a); s.ErrKind != "" || !s.NewHost {
		t.Fatalf("первый вход должен пройти молча: errKind=%q newHost=%v: %s", s.ErrKind, s.NewHost, s.Error)
	}
	select {
	case p := <-seen:
		if p != "secret-pass" {
			t.Fatal("не тот пароль")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("на новый сервер пароль должен уйти")
	}
	if a.known.get(addr) == "" {
		t.Fatal("ключ нового сервера не запомнен")
	}
	stop()

	// тот же адрес, другой ключ — подмена: пароль не уходит
	_, port, _ := net.SplitHostPort(addr)
	seen2 := make(chan string, 10)
	var addr2 string
	for i := 0; i < 20; i++ {
		_, priv, _ := ed25519.GenerateKey(rand.Reader)
		signer, _ := ssh.NewSignerFromKey(priv)
		config := &ssh.ServerConfig{PasswordCallback: func(_ ssh.ConnMetadata, p []byte) (*ssh.Permissions, error) {
			seen2 <- string(p)
			return nil, fmt.Errorf("stop")
		}}
		config.AddHostKey(signer)
		l, err := net.Listen("tcp", "127.0.0.1:"+port)
		if err != nil {
			time.Sleep(50 * time.Millisecond)
			continue
		}
		defer l.Close()
		addr2 = l.Addr().String()
		go func() {
			for {
				conn, e := l.Accept()
				if e != nil {
					return
				}
				go func() { _, _, _, _ = ssh.NewServerConn(conn, config) }()
			}
		}()
		break
	}
	if addr2 == "" {
		t.Skip("порт не освободился")
	}
	if err := a.login(addr2, "root", "secret-pass"); err != nil {
		t.Fatal(err)
	}
	if s := wait(a); s.ErrKind != "hostchanged" {
		t.Fatalf("ждала hostchanged, а тут %q", s.ErrKind)
	}
	select {
	case p := <-seen2:
		t.Fatalf("пароль ушёл на подменённый сервер: %q", p)
	default:
	}
}

// Файл с отпечатками не записался — человек узнаёт об этом, в этом окне войти всё равно можно.
func TestKnownHostsWriteFailure(t *testing.T) {
	dir := t.TempDir()
	blocker := dir + "/file"
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	k := newKnownHosts(blocker + "/sub/kh.json") // каталог внутри файла создать нельзя
	if err := k.set("1.2.3.4:22", "SHA256:abc"); err == nil {
		t.Fatal("ошибка записи проглочена")
	}
	if k.get("1.2.3.4:22") != "SHA256:abc" {
		t.Fatal("в памяти должно остаться")
	}
	ok := newKnownHosts(dir + "/kh.json")
	if err := ok.set("1.2.3.4:22", "SHA256:abc"); err != nil {
		t.Fatal(err)
	}
	if newKnownHosts(dir+"/kh.json").get("1.2.3.4:22") != "SHA256:abc" {
		t.Fatal("не сохранилось между запусками")
	}
}

// Связь оборвалась между входом и установкой (на телефоне — пока человек в Telegram):
// установщик должен тихо войти заново и доделать, а не писать «Не встало».
func TestInstallReconnects(t *testing.T) {
	testInstallReconnects(t, false)
}

func TestInstallReconnectsWithKey(t *testing.T) {
	testInstallReconnects(t, true)
}

func testInstallReconnects(t *testing.T, useKey bool) {
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, _ := ssh.NewSignerFromKey(priv)
	config := &ssh.ServerConfig{PasswordCallback: func(meta ssh.ConnMetadata, p []byte) (*ssh.Permissions, error) {
		if string(p) != "test-pass" {
			return nil, fmt.Errorf("bad")
		}
		return nil, nil
	}}
	var keyPath string
	if useKey {
		pub, clientKey, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		block, err := ssh.MarshalPrivateKey(clientKey, "test reconnect")
		if err != nil {
			t.Fatal(err)
		}
		keyPath = t.TempDir() + "/test key"
		if err := os.WriteFile(keyPath, pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatal(err)
		}
		allowed, err := ssh.NewPublicKey(pub)
		if err != nil {
			t.Fatal(err)
		}
		config.PasswordCallback = nil
		config.PublicKeyCallback = func(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if meta.User() != "root" || ssh.FingerprintSHA256(key) != ssh.FingerprintSHA256(allowed) {
				return nil, fmt.Errorf("bad key")
			}
			return nil, nil
		}
	}
	config.AddHostKey(signer)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	conns := make(chan struct{}, 10)
	go func() {
		for {
			conn, e := l.Accept()
			if e != nil {
				return
			}
			go func() {
				server, chans, reqs, e := ssh.NewServerConn(conn, config)
				if e != nil {
					return
				}
				conns <- struct{}{}
				defer server.Close()
				go func() {
					for r := range reqs {
						_ = r.Reply(true, nil) // keepalive
					}
				}()
				for ch := range chans {
					channel, requests, e := ch.Accept()
					if e != nil {
						return
					}
					go func() {
						defer channel.Close()
						for req := range requests {
							var payload struct{ Command string }
							_ = ssh.Unmarshal(req.Payload, &payload)
							_ = req.Reply(true, nil)
							switch payload.Command {
							case installCommand:
								_, _ = bufio.NewReader(channel).ReadString('\n')
								fmt.Fprintln(channel, `{"bot":"test_kombain_bot","code":"012345"}`)
							case ownerCommand:
								fmt.Fprintln(channel, "12345")
							case "id -u":
								fmt.Fprintln(channel, "0")
							}
							_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
							return
						}
					}()
				}
			}()
		}
	}()
	addr := l.Addr().String()
	a := newInstaller()
	a.known = newKnownHosts(t.TempDir() + "/kh.json")
	defer a.close()
	if useKey {
		if err := a.loginKey(addr, "root", keyPath, ""); err != nil {
			t.Fatal(err)
		}
	} else if err := a.login(addr, "root", "test-pass"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && a.snapshot().Phase != "telegram" {
		time.Sleep(10 * time.Millisecond)
	}
	if a.snapshot().Phase != "telegram" {
		t.Fatalf("вход не прошёл: %+v", a.snapshot())
	}
	a.mu.Lock()
	_ = a.client.Close() // обрыв связи
	a.mu.Unlock()
	if a.needLogin() {
		t.Fatal("при обрыве вход заново не нужен — пароль в памяти")
	}
	if err := a.install("1234567890:AAH_test_token"); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) && a.snapshot().Phase != "done" {
		time.Sleep(20 * time.Millisecond)
	}
	s := a.snapshot()
	if s.Phase != "done" || s.Code != "012345" {
		t.Fatalf("после обрыва не доделал: %+v", s)
	}
	if !strings.Contains(s.Log, "подключаюсь заново") {
		t.Fatalf("в журнале нет переподключения: %q", s.Log)
	}
	if len(conns) < 2 {
		t.Fatal("второго входа не было")
	}
	data, _ := json.Marshal(s)
	if strings.Contains(string(data), "test-pass") {
		t.Fatal("пароль попал в состояние окна")
	}
	a.close()
	if a.pass != "" || a.signer != nil {
		t.Fatal("после закрытия пароль остался в памяти")
	}
}

// Связь пропала и войти заново не вышло: «Проверить ещё раз» не должно ронять программу.
func TestRetryWaitWithoutConnection(t *testing.T) {
	a := newInstaller()
	defer a.close()
	a.mu.Lock()
	a.host, a.user, a.pass = "127.0.0.1:1", "root", "x" // сюда не подключиться
	a.state.Code = "012345"
	a.state.Phase = "wait-error"
	a.mu.Unlock()
	for i := 0; i < 2; i++ {
		if err := a.retryWait(); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) && a.snapshot().Phase == "waiting" {
			time.Sleep(20 * time.Millisecond)
		}
		if s := a.snapshot(); s.Phase != "wait-error" {
			t.Fatalf("ждал wait-error, а тут %q", s.Phase)
		}
	}
	if _, err := run(nil, "true", "", nil); err == nil {
		t.Fatal("run без соединения должен вернуть ошибку")
	}
}
