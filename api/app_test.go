package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func newTestApp(t *testing.T) (*App, http.Handler, string) {
	t.Helper()
	dir := t.TempDir()
	media := filepath.Join(dir, "media")
	// фильм
	mustWrite(t, filepath.Join(media, "film-a", "master.m3u8"), "#EXTM3U\n")
	mustWrite(t, filepath.Join(media, "film-a", "meta.json"), `{"type":"film","title":"Фильм А","year":2020,"description":"d","genre":"драма","duration":6000,"language":"en","source":"s","license":"PD","hls":"master.m3u8","subtitles":[{"lang":"ru","label":"Русский","file":"subs/ru.vtt","playlist":"subs/ru.m3u8"}]}`)
	// сериал
	for _, e := range []string{"e01", "e02"} {
		mustWrite(t, filepath.Join(media, "show-b", e, "master.m3u8"), "#EXTM3U\n")
	}
	mustWrite(t, filepath.Join(media, "show-b", "meta.json"), `{"type":"series","title":"Сериал Б","year":2010,"description":"d","genre":"фантастика","language":"en","source":"s","license":"CC BY","episodes":[{"num":1,"title":"Один","dir":"e01","duration":1800},{"num":2,"title":"Два","dir":"e02","duration":1800}]}`)
	// битый тайтл — не должен попасть в каталог
	mustWrite(t, filepath.Join(media, "broken", "meta.json"), `{"type":"film","title":"Нет плейлиста"}`)
	// временная папка prepare — игнорируется
	mustWrite(t, filepath.Join(media, ".tmp-x", "meta.json"), `{"type":"film","title":"tmp"}`)

	hash, err := HashPassword("secret-pass", 1000)
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		DBPath: filepath.Join(dir, "db", "portal.db"), MediaDir: media, LeasesFile: filepath.Join(dir, "leases"),
		TrustProxy: true, PortalBaseURL: "http://10.10.0.1", PortalHost: "portal.lan", PortalIP: "10.10.0.1",
		PassTTL: 2 * time.Hour, ScanInterval: time.Hour, AdminPath: "adm", AdminHash: hash,
		AdminMaxAttempts: 3, AdminLockWindow: time.Minute,
	}
	db, err := OpenDB(cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	app, err := NewApp(cfg, db)
	if err != nil {
		t.Fatal(err)
	}
	return app, app.Handler(), dir
}

func mustWrite(t *testing.T, p, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

type reqOpt struct {
	ip, host, ua, cookie string
	body                 any
}

func do(t *testing.T, h http.Handler, method, path string, o reqOpt) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if o.body != nil {
		_ = json.NewEncoder(&buf).Encode(o.body)
	}
	r := httptest.NewRequest(method, path, &buf)
	r.RemoteAddr = "127.0.0.1:5555"
	if o.ip != "" {
		r.Header.Set("X-Real-IP", o.ip)
	}
	if o.host != "" {
		r.Header.Set("X-Forwarded-Host", o.host)
		r.Host = o.host
	}
	if o.ua != "" {
		r.Header.Set("User-Agent", o.ua)
	}
	if o.cookie != "" {
		r.Header.Set("Cookie", o.cookie)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func decode(t *testing.T, w *httptest.ResponseRecorder, v any) {
	t.Helper()
	if err := json.Unmarshal(w.Body.Bytes(), v); err != nil {
		t.Fatalf("decode %q: %v", w.Body.String(), err)
	}
}

// ---------------------------------------------------------------- captive

func TestClassifyProbe(t *testing.T) {
	cases := []struct {
		host, path, ua string
		want           probeKind
	}{
		{"connectivitycheck.gstatic.com", "/generate_204", "", probe204},
		{"clients3.google.com", "/generate_204", "", probe204},
		{"www.google.com", "/gen_204", "", probe204},
		{"connect.rom.miui.com", "/generate_204?x=1", "", probe204},
		{"captive.apple.com", "/hotspot-detect.html", "CaptiveNetworkSupport-481 wispr", probeApple},
		{"www.apple.com", "/library/test/success.html", "", probeApple},
		{"captive.apple.com", "/", "", probeApple},
		{"www.msftconnecttest.com", "/connecttest.txt", "Microsoft NCSI", probeMSConnect},
		{"ipv6.msftconnecttest.com", "/connecttest.txt", "", probeMSConnect},
		{"www.msftncsi.com", "/ncsi.txt", "", probeMSNCSI},
		{"detectportal.firefox.com", "/success.txt", "", probeFirefoxTxt},
		{"detectportal.firefox.com", "/canonical.html", "", probeFirefoxCanon},
		{"nmcheck.gnome.org", "/check_network_status.txt", "", probeNM},
		{"example.com", "/", "Mozilla/5.0", probeUnknown},
	}
	for _, c := range cases {
		if got := classifyProbe(c.host, c.path, c.ua); got != c.want {
			t.Errorf("%s%s: got %v want %v", c.host, c.path, got, c.want)
		}
	}
}

func TestCaptiveFlow(t *testing.T) {
	_, h, _ := newTestApp(t)
	ip := "10.10.0.77"
	probes := []struct{ host, path, ua string }{
		{"captive.apple.com", "/hotspot-detect.html", "CaptiveNetworkSupport"},
		{"connectivitycheck.gstatic.com", "/generate_204", "Dalvik"},
		{"www.msftconnecttest.com", "/connecttest.txt", "Microsoft NCSI"},
	}
	// 1. Не подтвердил — 302 на /welcome
	for _, p := range probes {
		w := do(t, h, "GET", "/captive"+p.path, reqOpt{ip: ip, host: p.host, ua: p.ua})
		if w.Code != 302 || w.Header().Get("Location") != "http://10.10.0.1/welcome" {
			t.Fatalf("%s before accept: %d %s", p.host, w.Code, w.Header().Get("Location"))
		}
		if !strings.Contains(w.Header().Get("Cache-Control"), "no-store") {
			t.Errorf("captive response must not be cached")
		}
	}
	// 2. «Продолжить»
	w := do(t, h, "POST", "/api/portal/accept", reqOpt{ip: ip, body: map[string]string{"device_id": newUUID()}})
	if w.Code != 200 {
		t.Fatalf("accept: %d", w.Code)
	}
	// 3. Ответы, которые ждут ОС
	w = do(t, h, "GET", "/captive/hotspot-detect.html", reqOpt{ip: ip, host: "captive.apple.com"})
	if w.Code != 200 || !strings.Contains(w.Body.String(), "<BODY>Success</BODY>") {
		t.Fatalf("apple: %d %q", w.Code, w.Body.String())
	}
	w = do(t, h, "GET", "/captive/generate_204", reqOpt{ip: ip, host: "connectivitycheck.gstatic.com"})
	if w.Code != 204 {
		t.Fatalf("android: %d", w.Code)
	}
	w = do(t, h, "GET", "/captive/connecttest.txt", reqOpt{ip: ip, host: "www.msftconnecttest.com"})
	if w.Body.String() != "Microsoft Connect Test" {
		t.Fatalf("windows: %q", w.Body.String())
	}
	w = do(t, h, "GET", "/captive/ncsi.txt", reqOpt{ip: ip, host: "www.msftncsi.com"})
	if w.Body.String() != "Microsoft NCSI" {
		t.Fatalf("ncsi: %q", w.Body.String())
	}
	// Обычный сайт после подтверждения — на главную портала
	w = do(t, h, "GET", "/captive/news", reqOpt{ip: ip, host: "example.com"})
	if w.Code != 302 || w.Header().Get("Location") != "http://10.10.0.1/" {
		t.Fatalf("browser: %d %s", w.Code, w.Header().Get("Location"))
	}
	// Другой клиент всё ещё не подтверждён
	w = do(t, h, "GET", "/captive/generate_204", reqOpt{ip: "10.10.0.78", host: "connectivitycheck.gstatic.com"})
	if w.Code != 302 {
		t.Fatalf("other client: %d", w.Code)
	}
	// RFC 8908
	w = do(t, h, "GET", "/api/capport", reqOpt{ip: ip})
	var cp map[string]any
	decode(t, w, &cp)
	if cp["captive"] != false || w.Header().Get("Content-Type") != "application/captive+json" {
		t.Fatalf("capport: %v", cp)
	}
}

func TestPassSurvivesRestartAndMACChange(t *testing.T) {
	app, h, dir := newTestApp(t)
	leases := filepath.Join(dir, "leases")
	exp := time.Now().Add(time.Hour).Unix()
	mustWrite(t, leases, strings.Join([]string{
		itoa(exp) + " aa:bb:cc:dd:ee:01 10.10.0.50 phone1 *",
	}, "\n"))
	do(t, h, "POST", "/api/portal/accept", reqOpt{ip: "10.10.0.50", body: map[string]string{}})
	if ok, _ := app.passes.Check("10.10.0.50"); !ok {
		t.Fatal("pass not granted")
	}
	// «перезапуск»: новое хранилище читает из БД
	ps := NewPassStore(app.db, app.leases, time.Hour)
	if err := ps.Load(); err != nil {
		t.Fatal(err)
	}
	if ok, _ := ps.Check("10.10.0.50"); !ok {
		t.Fatal("pass lost after restart")
	}
	// IP достался другому устройству (новый MAC) — пропуск недействителен
	time.Sleep(10 * time.Millisecond)
	mustWrite(t, leases, itoa(exp)+" aa:bb:cc:dd:ee:99 10.10.0.50 phone2 *\n")
	os.Chtimes(leases, time.Now().Add(time.Second), time.Now().Add(time.Second))
	if ok, _ := ps.Check("10.10.0.50"); ok {
		t.Fatal("pass must be invalid for another MAC")
	}
	if n := app.leases.Active(); n != 1 {
		t.Fatalf("active leases: %d", n)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// ---------------------------------------------------------------- каталог и прогресс

func TestCatalog(t *testing.T) {
	_, h, _ := newTestApp(t)
	w := do(t, h, "GET", "/api/catalog", reqOpt{})
	var cat struct {
		Sections []struct {
			Kind  string         `json:"kind"`
			Items []TitleSummary `json:"items"`
		} `json:"sections"`
	}
	decode(t, w, &cat)
	if len(cat.Sections) != 3 || len(cat.Sections[0].Items) != 1 || len(cat.Sections[1].Items) != 1 {
		t.Fatalf("catalog: %+v", cat)
	}
	w = do(t, h, "GET", "/api/titles/show-b", reqOpt{})
	var tf TitleFull
	decode(t, w, &tf)
	if len(tf.Episodes) != 2 || tf.Episodes[0].HLS != "/media/show-b/e01/master.m3u8" || tf.Duration != 3600 {
		t.Fatalf("title: %+v", tf)
	}
	w = do(t, h, "GET", "/api/titles/film-a", reqOpt{})
	decode(t, w, &tf)
	if tf.Subtitles[0].File != "/media/film-a/subs/ru.vtt" {
		t.Fatalf("subs: %+v", tf.Subtitles)
	}
	if do(t, h, "GET", "/api/titles/broken", reqOpt{}).Code != 404 {
		t.Fatal("broken title must be skipped")
	}
}

func TestNewTitleWithoutRestart(t *testing.T) {
	app, h, dir := newTestApp(t)
	media := filepath.Join(dir, "media")
	mustWrite(t, filepath.Join(media, "film-new", "master.m3u8"), "#EXTM3U\n")
	mustWrite(t, filepath.Join(media, "film-new", "meta.json"), `{"type":"cartoon","title":"Новый мульт","year":2024,"description":"d","genre":"анимация","duration":600,"language":"en","source":"s","license":"CC BY"}`)
	if err := app.catalog.Scan(); err != nil {
		t.Fatal(err)
	}
	if do(t, h, "GET", "/api/titles/film-new", reqOpt{}).Code != 200 {
		t.Fatal("new title not visible after scan")
	}
	os.RemoveAll(filepath.Join(media, "film-new"))
	_ = app.catalog.Scan()
	if do(t, h, "GET", "/api/titles/film-new", reqOpt{}).Code != 404 {
		t.Fatal("removed title still visible")
	}
}

func TestProgressAndContinue(t *testing.T) {
	_, h, _ := newTestApp(t)
	var reg struct {
		DeviceID string `json:"device_id"`
	}
	decode(t, do(t, h, "POST", "/api/devices", reqOpt{ip: "10.10.0.20", ua: "UA-1", body: map[string]string{}}), &reg)
	if !uuidRe.MatchString(reg.DeviceID) {
		t.Fatalf("device id %q", reg.DeviceID)
	}
	save := func(title, ep string, pos, watched float64) {
		w := do(t, h, "POST", "/api/progress", reqOpt{ip: "10.10.0.20", body: map[string]any{
			"device_id": reg.DeviceID, "title_id": title, "episode_id": ep, "position": pos, "duration": 0, "watched": watched}})
		if w.Code != 200 {
			t.Fatalf("save: %d %s", w.Code, w.Body.String())
		}
	}
	save("film-a", "", 600, 15)
	save("film-a", "", 615, 15)
	save("show-b", "show-b/e01", 1790, 15) // досмотрено
	save("show-b", "show-b/e02", 100, 15)
	if w := do(t, h, "POST", "/api/progress", reqOpt{body: map[string]any{"device_id": reg.DeviceID, "title_id": "show-b", "episode_id": "show-b/e99"}}); w.Code != 400 {
		t.Fatalf("bad episode accepted: %d", w.Code)
	}
	var pr struct {
		Items []progressItem `json:"items"`
	}
	decode(t, do(t, h, "GET", "/api/progress?device_id="+reg.DeviceID, reqOpt{}), &pr)
	if len(pr.Items) != 2 {
		t.Fatalf("continue block: %+v", pr.Items)
	}
	if pr.Items[0].TitleID != "show-b" || pr.Items[0].EpNum != 2 {
		t.Fatalf("latest first: %+v", pr.Items[0])
	}
	if pr.Items[1].Position != 615 {
		t.Fatalf("film position: %+v", pr.Items[1])
	}
	decode(t, do(t, h, "GET", "/api/progress?device_id="+reg.DeviceID+"&title_id=show-b", reqOpt{}), &pr)
	if len(pr.Items) != 2 {
		t.Fatalf("episodes progress: %+v", pr.Items)
	}
}

// ---------------------------------------------------------------- админка

func login(t *testing.T, h http.Handler, ip, pw string) *httptest.ResponseRecorder {
	return do(t, h, "POST", "/adm/api/login", reqOpt{ip: ip, body: map[string]string{"password": pw}})
}

func TestAdminAuthAndLockout(t *testing.T) {
	_, h, _ := newTestApp(t)
	if w := do(t, h, "GET", "/adm/api/stats", reqOpt{}); w.Code != 401 {
		t.Fatalf("stats without login: %d", w.Code)
	}
	for i := 0; i < 3; i++ {
		if w := login(t, h, "10.10.0.9", "wrong"); w.Code != 401 {
			t.Fatalf("wrong pw: %d", w.Code)
		}
	}
	if w := login(t, h, "10.10.0.9", "secret-pass"); w.Code != 429 {
		t.Fatalf("must be locked: %d", w.Code)
	}
	w := login(t, h, "10.10.0.10", "secret-pass")
	if w.Code != 200 {
		t.Fatalf("login other ip: %d %s", w.Code, w.Body.String())
	}
	ck := w.Result().Cookies()[0]
	if !ck.HttpOnly || ck.Path != "/adm/" {
		t.Fatalf("cookie: %+v", ck)
	}
	if w := do(t, h, "GET", "/adm/api/monitor", reqOpt{cookie: ck.Name + "=" + ck.Value}); w.Code != 200 {
		t.Fatalf("monitor: %d", w.Code)
	}
}

// Сценарий приёмки «Статистика на 3 устройствах»: цифры панели совпадают с ожидаемыми.
func TestStatsScenarioThreeDevices(t *testing.T) {
	_, h, _ := newTestApp(t)
	ck := login(t, h, "10.10.0.5", "secret-pass").Result().Cookies()[0]
	auth := ck.Name + "=" + ck.Value

	if w := do(t, h, "POST", "/adm/api/trips/start", reqOpt{cookie: auth, body: map[string]string{"name": "Тест"}}); w.Code != 200 {
		t.Fatalf("trip start: %d", w.Code)
	}
	devs := make([]string, 3)
	for i := range devs {
		var r struct {
			DeviceID string `json:"device_id"`
		}
		ip := "10.10.0." + string(rune('1'+i)) + "1"
		decode(t, do(t, h, "POST", "/api/devices", reqOpt{ip: ip, body: map[string]string{}}), &r)
		devs[i] = r.DeviceID
		do(t, h, "POST", "/api/portal/accept", reqOpt{ip: ip, body: map[string]string{"device_id": r.DeviceID}})
	}
	prog := func(dev, title, ep string, pos, watched float64) {
		do(t, h, "POST", "/api/progress", reqOpt{body: map[string]any{"device_id": dev, "title_id": title, "episode_id": ep, "position": pos, "watched": watched}})
	}
	// Устройство 1: фильм А целиком (100 мин), устройство 2: половина фильма А, устройство 3: серия 1
	prog(devs[0], "film-a", "", 5990, 60*100)
	prog(devs[1], "film-a", "", 3000, 60*50)
	prog(devs[2], "show-b", "show-b/e01", 900, 60*15)
	do(t, h, "POST", "/api/events", reqOpt{body: map[string]any{"device_id": devs[2], "type": "stall", "title_id": "show-b", "data": map[string]any{"duration": 3.2}}})
	do(t, h, "POST", "/api/events", reqOpt{body: map[string]any{"device_id": devs[1], "type": "stall", "title_id": "film-a", "data": map[string]any{"duration": 0.8}}})

	var st struct {
		Summary summary     `json:"summary"`
		Titles  []titleStat `json:"titles"`
	}
	decode(t, do(t, h, "GET", "/adm/api/stats?trip=current", reqOpt{cookie: auth}), &st)
	s := st.Summary
	// watched ограничен 60 с на запрос — так защищаемся от мусора
	if s.UniqueDevices != 3 || s.Views != 3 || s.WatchingDevices != 3 || s.Completed != 1 || s.PortalAccepts != 3 ||
		s.Stalls != 2 || s.StallsOver2s != 1 || s.Minutes != 3 {
		t.Fatalf("summary: %+v", s)
	}
	var fa titleStat
	for _, x := range st.Titles {
		if x.ID == "film-a" {
			fa = x
		}
	}
	if fa.Views != 2 || fa.Devices != 2 || fa.Completed != 1 || fa.CompletionRate != 0.5 {
		t.Fatalf("film-a: %+v", fa)
	}
	// Завершаем рейс: новые просмотры идут вне рейса и не портят его статистику
	do(t, h, "POST", "/adm/api/trips/stop", reqOpt{cookie: auth})
	prog(devs[0], "show-b", "show-b/e02", 10, 10)
	decode(t, do(t, h, "GET", "/adm/api/stats?trip=1", reqOpt{cookie: auth}), &st)
	if st.Summary.Views != 3 {
		t.Fatalf("closed trip changed: %+v", st.Summary)
	}
	decode(t, do(t, h, "GET", "/adm/api/stats", reqOpt{cookie: auth}), &st)
	if st.Summary.Views != 4 {
		t.Fatalf("all-time views: %+v", st.Summary)
	}
	// Скрытие тайтла
	do(t, h, "POST", "/adm/api/titles/film-a/visibility", reqOpt{cookie: auth, body: map[string]bool{"hidden": true}})
	if do(t, h, "GET", "/api/titles/film-a", reqOpt{}).Code != 404 {
		t.Fatal("hidden title is visible")
	}
	// CSV для Excel
	w := do(t, h, "GET", "/adm/api/export.csv?type=titles&trip=1", reqOpt{cookie: auth})
	body := w.Body.Bytes()
	if !bytes.HasPrefix(body, []byte{0xEF, 0xBB, 0xBF}) || !bytes.Contains(body, []byte("film-a;Фильм А;Фильм;да;2;2;2;1;0,5")) {
		t.Fatalf("csv: %q", string(body))
	}
}
