package main

import (
	"log/slog"
	"math"
	"net/http"
	"strings"
)

// GET /api/catalog
func (a *App) handleCatalog(w http.ResponseWriter, r *http.Request) {
	type section struct {
		Kind  string         `json:"kind"`
		Title string         `json:"title"`
		Items []TitleSummary `json:"items"`
	}
	secs := []*section{
		{Kind: "film", Title: kindNames["film"], Items: []TitleSummary{}},
		{Kind: "series", Title: kindNames["series"], Items: []TitleSummary{}},
		{Kind: "cartoon", Title: kindNames["cartoon"], Items: []TitleSummary{}},
	}
	for _, t := range a.catalog.All(false) {
		secs[kindOrder[t.Kind]].Items = append(secs[kindOrder[t.Kind]].Items, t.TitleSummary)
	}
	writeJSON(w, 200, map[string]any{"sections": secs})
}

// GET /api/titles/{id}
func (a *App) handleTitle(w http.ResponseWriter, r *http.Request) {
	t, ok := a.catalog.Get(r.PathValue("id"), false)
	if !ok {
		writeErr(w, 404, "not found")
		return
	}
	writeJSON(w, 200, t)
}

// POST /api/devices {device_id} -> {device_id}
// Устройство = случайный UUID из localStorage + User-Agent.
func (a *App) handleRegisterDevice(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DeviceID string `json:"device_id"`
		Page     string `json:"page"`
		Mini     bool   `json:"mini_browser"`
	}
	_ = readJSON(r, &req)
	id := req.DeviceID
	if !uuidRe.MatchString(id) {
		id = newUUID()
	}
	id = strings.ToLower(id)
	ip := a.clientIP(r)
	ua := clampStr(r.UserAgent(), 400)
	t := now()
	_, err := a.db.W.Exec(`INSERT INTO devices(id, user_agent, first_ip, last_ip, first_seen, last_seen) VALUES(?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET user_agent=excluded.user_agent, last_ip=excluded.last_ip, last_seen=excluded.last_seen`,
		id, ua, ip, ip, t, t)
	if err != nil {
		slog.Error("register device", "err", err)
		writeErr(w, 500, "db")
		return
	}
	data := clampStr(req.Page, 100)
	if req.Mini {
		data += " mini"
	}
	a.logEvent(id, ip, "visit", "", "", data)
	passed, _ := a.passes.Check(ip)
	writeJSON(w, 200, map[string]any{"device_id": id, "portal_passed": passed})
}

type progressItem struct {
	TitleID   string  `json:"title_id"`
	EpisodeID string  `json:"episode_id"`
	Position  float64 `json:"position"`
	Duration  float64 `json:"duration"`
	Completed bool    `json:"completed"`
	UpdatedAt int64   `json:"updated_at"`
	Title     string  `json:"title,omitempty"`
	Kind      string  `json:"kind,omitempty"`
	EpNum     int     `json:"episode_num,omitempty"`
	EpTitle   string  `json:"episode_title,omitempty"`
}

// GET /api/progress?device_id=...[&title_id=...]
// Без title_id — блок «Продолжить просмотр»: последний незавершённый просмотр по каждому тайтлу.
// С title_id — позиции по всем сериям тайтла.
func (a *App) handleGetProgress(w http.ResponseWriter, r *http.Request) {
	dev := strings.ToLower(r.URL.Query().Get("device_id"))
	if !uuidRe.MatchString(dev) {
		writeJSON(w, 200, map[string]any{"items": []any{}})
		return
	}
	titleID := r.URL.Query().Get("title_id")
	q := `SELECT title_id, episode_id, position_sec, duration_sec, completed, updated_at FROM views WHERE device_id=?`
	args := []any{dev}
	if titleID != "" {
		q += ` AND title_id=?`
		args = append(args, titleID)
	}
	q += ` ORDER BY updated_at DESC LIMIT 500`
	rows, err := a.db.R.Query(q, args...)
	if err != nil {
		writeErr(w, 500, "db")
		return
	}
	defer rows.Close()
	items := []progressItem{}
	seenTitle := map[string]bool{}
	seenItem := map[string]bool{}
	for rows.Next() {
		var p progressItem
		var comp int
		if err := rows.Scan(&p.TitleID, &p.EpisodeID, &p.Position, &p.Duration, &comp, &p.UpdatedAt); err != nil {
			continue
		}
		p.Completed = comp == 1
		// одна запись на тайтл/серию — самая свежая (просмотры разных рейсов)
		if k := p.TitleID + "|" + p.EpisodeID; seenItem[k] {
			continue
		} else {
			seenItem[k] = true
		}
		t, ok := a.catalog.Get(p.TitleID, false)
		if !ok {
			continue
		}
		p.Title, p.Kind = t.Title, t.Kind
		for _, e := range t.Episodes {
			if e.ID == p.EpisodeID {
				p.EpNum, p.EpTitle = e.Num, e.Title
			}
		}
		if titleID == "" {
			// «Продолжить просмотр»: по одному (последнему) элементу на тайтл
			if seenTitle[p.TitleID] {
				continue
			}
			seenTitle[p.TitleID] = true
			if p.Completed || p.Position < 10 {
				continue
			}
		}
		items = append(items, p)
	}
	writeJSON(w, 200, map[string]any{"items": items})
}

// POST /api/progress — плеер шлёт каждые 15 секунд и при паузе/уходе со страницы.
func (a *App) handleSaveProgress(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DeviceID  string  `json:"device_id"`
		TitleID   string  `json:"title_id"`
		EpisodeID string  `json:"episode_id"`
		Position  float64 `json:"position"`
		Duration  float64 `json:"duration"`
		Watched   float64 `json:"watched"` // секунд реально просмотрено с прошлой отправки
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, 400, "bad json")
		return
	}
	req.DeviceID = strings.ToLower(req.DeviceID)
	if !uuidRe.MatchString(req.DeviceID) {
		writeErr(w, 400, "device_id")
		return
	}
	t, ok := a.catalog.Get(req.TitleID, true)
	if !ok {
		writeErr(w, 404, "title")
		return
	}
	if len(t.Episodes) > 0 {
		found := false
		for _, e := range t.Episodes {
			if e.ID == req.EpisodeID {
				found = true
				if req.Duration <= 0 {
					req.Duration = float64(e.Duration)
				}
			}
		}
		if !found {
			writeErr(w, 400, "episode_id")
			return
		}
	} else {
		req.EpisodeID = ""
		if req.Duration <= 0 {
			req.Duration = float64(t.Duration)
		}
	}
	if math.IsNaN(req.Position) || req.Position < 0 {
		req.Position = 0
	}
	if math.IsNaN(req.Watched) || req.Watched < 0 {
		req.Watched = 0
	}
	if req.Watched > 60 { // защита от мусора: между отправками не больше минуты
		req.Watched = 60
	}
	completed := 0
	if req.Duration > 0 && (req.Position >= req.Duration*0.9 || (req.Duration > 300 && req.Duration-req.Position < 60)) {
		completed = 1
	}
	trip := a.trip.Load()
	ts := now()
	_, err := a.db.W.Exec(`INSERT INTO views(device_id, title_id, episode_id, trip_id, started_at, updated_at, position_sec, duration_sec, watched_sec, completed)
		VALUES(?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(device_id, title_id, episode_id, trip_id) DO UPDATE SET
		  updated_at=excluded.updated_at, position_sec=excluded.position_sec, duration_sec=excluded.duration_sec,
		  watched_sec=views.watched_sec+excluded.watched_sec, completed=MAX(views.completed, excluded.completed)`,
		req.DeviceID, req.TitleID, req.EpisodeID, trip, ts, ts, req.Position, req.Duration, req.Watched, completed)
	if err != nil {
		slog.Error("save progress", "err", err)
		writeErr(w, 500, "db")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "completed": completed == 1})
}

var allowedEvents = map[string]bool{
	"play": true, "pause": true, "ended": true, "stall": true, "error": true, "quality": true,
	"subtitles": true, "open_title": true, "mini_browser": true, "seek": true,
}

// POST /api/events
func (a *App) handleEvent(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DeviceID  string         `json:"device_id"`
		Type      string         `json:"type"`
		TitleID   string         `json:"title_id"`
		EpisodeID string         `json:"episode_id"`
		Data      map[string]any `json:"data"`
	}
	if err := readJSON(r, &req); err != nil || !allowedEvents[req.Type] {
		writeErr(w, 400, "bad event")
		return
	}
	if !uuidRe.MatchString(req.DeviceID) {
		req.DeviceID = ""
	}
	data := ""
	if len(req.Data) > 0 {
		var sb strings.Builder
		_ = jsonEncode(&sb, req.Data)
		data = strings.TrimSpace(sb.String())
	}
	a.logEvent(strings.ToLower(req.DeviceID), a.clientIP(r), req.Type, clampStr(req.TitleID, 100), clampStr(req.EpisodeID, 120), clampStr(data, 1000))
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) logEvent(dev, ip, typ, title, ep, data string) {
	_, err := a.db.W.Exec(`INSERT INTO events(ts, device_id, ip, type, title_id, episode_id, trip_id, data) VALUES(?,?,?,?,?,?,?,?)`,
		now(), dev, ip, typ, title, ep, a.trip.Load(), data)
	if err != nil {
		slog.Error("log event", "err", err)
	}
}
