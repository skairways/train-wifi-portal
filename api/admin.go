package main

import (
	"database/sql"
	"encoding/csv"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// scope: trip=all (по умолчанию) | current | <id>
type scope struct {
	All    bool
	TripID int64
	Trip   *tripInfo
}

type tripInfo struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	StartedAt int64  `json:"started_at"`
	EndedAt   *int64 `json:"ended_at"`
	Active    bool   `json:"active"`
}

func (a *App) parseScope(r *http.Request) (scope, error) {
	v := r.URL.Query().Get("trip")
	switch v {
	case "", "all":
		return scope{All: true}, nil
	case "current":
		id := a.trip.Load()
		if id == 0 {
			return scope{}, errors.New("рейс не запущен")
		}
		v = strconv.FormatInt(id, 10)
	}
	id, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return scope{}, errors.New("bad trip")
	}
	t, err := a.getTrip(id)
	if err != nil {
		return scope{}, errors.New("рейс не найден")
	}
	return scope{TripID: id, Trip: t}, nil
}

func (a *App) getTrip(id int64) (*tripInfo, error) {
	t := &tripInfo{}
	var ended sql.NullInt64
	err := a.db.R.QueryRow(`SELECT id, name, started_at, ended_at FROM trips WHERE id=?`, id).Scan(&t.ID, &t.Name, &t.StartedAt, &ended)
	if err != nil {
		return nil, err
	}
	if ended.Valid {
		t.EndedAt = &ended.Int64
	}
	t.Active = !ended.Valid
	return t, nil
}

func (s scope) where(prefix string) (string, []any) {
	if s.All {
		return prefix + " 1=1", nil
	}
	return prefix + " trip_id=?", []any{s.TripID}
}

type titleStat struct {
	ID             string  `json:"id"`
	Title          string  `json:"title"`
	Kind           string  `json:"kind"`
	Hidden         bool    `json:"hidden"`
	Views          int     `json:"views"`
	Devices        int     `json:"devices"`
	Minutes        float64 `json:"minutes"`
	Completed      int     `json:"completed"`
	CompletionRate float64 `json:"completion_rate"`
}

type summary struct {
	UniqueDevices    int     `json:"unique_devices"`
	WatchingDevices  int     `json:"watching_devices"`
	Views            int     `json:"views"`
	Minutes          float64 `json:"minutes"`
	Completed        int     `json:"completed"`
	CompletionRate   float64 `json:"completion_rate"`
	PortalAccepts    int     `json:"portal_accepts"`
	Stalls           int     `json:"stalls"`
	StallsOver2s     int     `json:"stalls_over_2s"`
	PlaybackErrors   int     `json:"playback_errors"`
	MultiUUIDIPs     int     `json:"multi_uuid_ips"`
	MiniBrowserVisit int     `json:"mini_browser_visits"`
	ActiveClients    int     `json:"active_clients"`
	WatchingNow      int     `json:"watching_now"`
	LeasesAvailable  bool    `json:"leases_available"`
}

func (a *App) computeStats(s scope) (summary, []titleStat, error) {
	var sum summary
	wv, av := s.where("WHERE")
	we, ae := s.where("AND")

	q := func(dst any, query string, args ...any) error {
		return a.db.R.QueryRow(query, args...).Scan(dst)
	}
	var err error
	if s.All {
		err = q(&sum.UniqueDevices, `SELECT COUNT(*) FROM devices`)
	} else {
		err = q(&sum.UniqueDevices, `SELECT COUNT(DISTINCT device_id) FROM events WHERE device_id!='' AND trip_id=?`, s.TripID)
	}
	if err != nil {
		return sum, nil, err
	}
	var watched float64
	if err := a.db.R.QueryRow(`SELECT COUNT(*), COUNT(DISTINCT device_id), COALESCE(SUM(watched_sec),0), COALESCE(SUM(completed),0) FROM views `+wv, av...).
		Scan(&sum.Views, &sum.WatchingDevices, &watched, &sum.Completed); err != nil {
		return sum, nil, err
	}
	sum.Minutes = round1(watched / 60)
	if sum.Views > 0 {
		sum.CompletionRate = round3(float64(sum.Completed) / float64(sum.Views))
	}
	_ = q(&sum.PortalAccepts, `SELECT COUNT(*) FROM events WHERE type='portal_accept' `+we, ae...)
	_ = q(&sum.Stalls, `SELECT COUNT(*) FROM events WHERE type='stall' `+we, ae...)
	_ = q(&sum.StallsOver2s, `SELECT COUNT(*) FROM events WHERE type='stall' AND CAST(json_extract(data,'$.duration') AS REAL) > 2 `+we, ae...)
	_ = q(&sum.PlaybackErrors, `SELECT COUNT(*) FROM events WHERE type='error' `+we, ae...)
	_ = q(&sum.MultiUUIDIPs, `SELECT COUNT(*) FROM (SELECT ip FROM events WHERE type='visit' AND device_id!='' `+we+` GROUP BY ip HAVING COUNT(DISTINCT device_id) > 1)`, ae...)
	_ = q(&sum.MiniBrowserVisit, `SELECT COUNT(*) FROM events WHERE type='visit' AND data LIKE '%mini%' `+we, ae...)
	_ = q(&sum.WatchingNow, `SELECT COUNT(DISTINCT device_id) FROM views WHERE updated_at > ?`, now()-45)
	sum.ActiveClients = a.leases.Active()
	sum.LeasesAvailable = a.leases.Available()

	// По тайтлам
	stats := map[string]*titleStat{}
	list := []titleStat{}
	for _, t := range a.catalog.All(true) {
		ts := &titleStat{ID: t.ID, Title: t.Title, Kind: t.Kind, Hidden: t.Hidden}
		stats[t.ID] = ts
	}
	rows, err := a.db.R.Query(`SELECT title_id, COUNT(*), COUNT(DISTINCT device_id), COALESCE(SUM(watched_sec),0), COALESCE(SUM(completed),0) FROM views `+wv+` GROUP BY title_id`, av...)
	if err != nil {
		return sum, nil, err
	}
	for rows.Next() {
		var id string
		var v, d, c int
		var ws float64
		if err := rows.Scan(&id, &v, &d, &ws, &c); err != nil {
			continue
		}
		ts, ok := stats[id]
		if !ok {
			ts = &titleStat{ID: id, Title: id + " (удалён)", Kind: "?"}
			stats[id] = ts
		}
		ts.Views, ts.Devices, ts.Minutes, ts.Completed = v, d, round1(ws/60), c
		if v > 0 {
			ts.CompletionRate = round3(float64(c) / float64(v))
		}
	}
	rows.Close()
	for _, t := range a.catalog.All(true) {
		list = append(list, *stats[t.ID])
		delete(stats, t.ID)
	}
	for _, ts := range stats {
		list = append(list, *ts)
	}
	return sum, list, nil
}

func round1(f float64) float64 { return float64(int64(f*10+0.5)) / 10 }
func round3(f float64) float64 { return float64(int64(f*1000+0.5)) / 1000 }

func (a *App) handleAdminStats(w http.ResponseWriter, r *http.Request) {
	s, err := a.parseScope(r)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	sum, titles, err := a.computeStats(s)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{
		"scope":   map[bool]string{true: "all", false: "trip"}[s.All],
		"trip":    s.Trip,
		"summary": sum,
		"titles":  titles,
		"now":     now(),
	})
}

// --- Рейсы ---

func (a *App) listTrips() ([]tripInfo, error) {
	rows, err := a.db.R.Query(`SELECT id, name, started_at, ended_at FROM trips ORDER BY id DESC LIMIT 200`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []tripInfo{}
	for rows.Next() {
		var t tripInfo
		var ended sql.NullInt64
		if err := rows.Scan(&t.ID, &t.Name, &t.StartedAt, &ended); err != nil {
			return nil, err
		}
		if ended.Valid {
			t.EndedAt = &ended.Int64
		}
		t.Active = !ended.Valid
		out = append(out, t)
	}
	return out, nil
}

func (a *App) handleAdminTrips(w http.ResponseWriter, r *http.Request) {
	trips, err := a.listTrips()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"trips": trips, "current": a.trip.Load()})
}

func (a *App) handleAdminTripStart(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
	}
	_ = readJSON(r, &req)
	if a.trip.Load() != 0 {
		writeErr(w, 409, "Рейс уже идёт — сначала завершите его")
		return
	}
	name := strings.TrimSpace(clampStr(req.Name, 100))
	if name == "" {
		name = "Рейс " + time.Now().Format("02.01.2006 15:04")
	}
	res, err := a.db.W.Exec(`INSERT INTO trips(name, started_at) VALUES(?,?)`, name, now())
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	id, _ := res.LastInsertId()
	a.trip.Store(id)
	a.logEvent("", a.clientIP(r), "trip_start", "", "", name)
	writeJSON(w, 200, map[string]any{"ok": true, "trip_id": id})
}

func (a *App) handleAdminTripStop(w http.ResponseWriter, r *http.Request) {
	id := a.trip.Load()
	if id == 0 {
		writeErr(w, 409, "Рейс не запущен")
		return
	}
	if _, err := a.db.W.Exec(`UPDATE trips SET ended_at=? WHERE id=?`, now(), id); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	a.logEvent("", a.clientIP(r), "trip_stop", "", "", strconv.FormatInt(id, 10))
	a.trip.Store(0)
	writeJSON(w, 200, map[string]any{"ok": true, "trip_id": id})
}

// --- Тайтлы ---

func (a *App) handleAdminTitles(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"titles": a.catalog.All(true)})
}

func (a *App) handleAdminVisibility(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Hidden bool `json:"hidden"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, 400, "bad json")
		return
	}
	if err := a.catalog.SetHidden(r.PathValue("id"), req.Hidden); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeErr(w, 404, "not found")
			return
		}
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (a *App) handleAdminRescan(w http.ResponseWriter, r *http.Request) {
	if err := a.catalog.Rescan(); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "titles": len(a.catalog.All(true))})
}

// --- Экспорт CSV для Excel: UTF-8 с BOM, разделитель «;», десятичная запятая ---

var kindSingle = map[string]string{"film": "Фильм", "series": "Сериал", "cartoon": "Мультфильм"}

func xnum(f float64) string { return strings.Replace(strconv.FormatFloat(f, 'f', -1, 64), ".", ",", 1) }

func xtime(ts int64) string {
	if ts == 0 {
		return ""
	}
	return time.Unix(ts, 0).Format("2006-01-02 15:04:05")
}

func (a *App) handleAdminExport(w http.ResponseWriter, r *http.Request) {
	s, err := a.parseScope(r)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	kind := r.URL.Query().Get("type")
	if kind == "" {
		kind = "titles"
	}
	scopeName := "all"
	if !s.All {
		scopeName = fmt.Sprintf("trip%d", s.TripID)
	}
	fname := fmt.Sprintf("portal_%s_%s_%s.csv", kind, scopeName, time.Now().Format("20060102_1504"))
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+fname+`"`)
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte{0xEF, 0xBB, 0xBF})
	cw := csv.NewWriter(w)
	cw.Comma = ';'
	cw.UseCRLF = true
	defer cw.Flush()

	switch kind {
	case "titles":
		sum, titles, err := a.computeStats(s)
		if err != nil {
			return
		}
		_ = cw.Write([]string{"ID", "Название", "Тип", "Скрыт", "Просмотры", "Устройства", "Минуты просмотра", "Досмотрели", "Доля досмотревших"})
		for _, t := range titles {
			_ = cw.Write([]string{t.ID, t.Title, kindSingle[t.Kind], map[bool]string{true: "да", false: "нет"}[t.Hidden],
				strconv.Itoa(t.Views), strconv.Itoa(t.Devices), xnum(t.Minutes), strconv.Itoa(t.Completed), xnum(t.CompletionRate)})
		}
		_ = cw.Write([]string{})
		_ = cw.Write([]string{"ИТОГО", "", "", "", strconv.Itoa(sum.Views), strconv.Itoa(sum.WatchingDevices), xnum(sum.Minutes), strconv.Itoa(sum.Completed), xnum(sum.CompletionRate)})
		_ = cw.Write([]string{"Уникальных устройств", strconv.Itoa(sum.UniqueDevices)})
		_ = cw.Write([]string{"Подтверждений портала", strconv.Itoa(sum.PortalAccepts)})
		_ = cw.Write([]string{"Остановок воспроизведения > 2 с", strconv.Itoa(sum.StallsOver2s)})
	case "views":
		wv, av := s.where("WHERE")
		rows, err := a.db.R.Query(`SELECT v.trip_id, v.device_id, v.title_id, v.episode_id, v.started_at, v.updated_at, v.position_sec, v.duration_sec, v.watched_sec, v.completed, COALESCE(d.user_agent,'')
			FROM views v LEFT JOIN devices d ON d.id=v.device_id `+strings.Replace(wv, "trip_id", "v.trip_id", 1)+` ORDER BY v.started_at`, av...)
		if err != nil {
			return
		}
		defer rows.Close()
		_ = cw.Write([]string{"Рейс", "Устройство", "Тайтл", "Серия", "Начало", "Обновлено", "Позиция, с", "Длительность, с", "Просмотрено, мин", "Досмотрел", "User-Agent"})
		for rows.Next() {
			var trip, st, up int64
			var dev, tid, ep, ua string
			var pos, dur, wsec float64
			var comp int
			if err := rows.Scan(&trip, &dev, &tid, &ep, &st, &up, &pos, &dur, &wsec, &comp, &ua); err != nil {
				continue
			}
			_ = cw.Write([]string{strconv.FormatInt(trip, 10), dev, tid, ep, xtime(st), xtime(up),
				xnum(round1(pos)), xnum(round1(dur)), xnum(round1(wsec / 60)), map[bool]string{true: "да", false: "нет"}[comp == 1], ua})
		}
	case "events":
		we, ae := s.where("WHERE")
		rows, err := a.db.R.Query(`SELECT ts, trip_id, type, device_id, ip, title_id, episode_id, data FROM events `+we+` ORDER BY id`, ae...)
		if err != nil {
			return
		}
		defer rows.Close()
		_ = cw.Write([]string{"Время", "Рейс", "Событие", "Устройство", "IP", "Тайтл", "Серия", "Данные"})
		for rows.Next() {
			var ts, trip int64
			var typ, dev, ip, tid, ep, data string
			if err := rows.Scan(&ts, &trip, &typ, &dev, &ip, &tid, &ep, &data); err != nil {
				continue
			}
			_ = cw.Write([]string{xtime(ts), strconv.FormatInt(trip, 10), typ, dev, ip, tid, ep, data})
		}
	default:
		_ = cw.Write([]string{"unknown type"})
	}
}

// --- Мониторинг ---

func (a *App) handleAdminMonitor(w http.ResponseWriter, r *http.Request) {
	m := collectHost(a.cfg.MediaDir, a.cfg.DBPath)
	m["active_clients"] = a.leases.Active()
	m["leases_available"] = a.leases.Available()
	var watching int
	_ = a.db.R.QueryRow(`SELECT COUNT(DISTINCT device_id) FROM views WHERE updated_at > ?`, now()-45).Scan(&watching)
	m["watching_now"] = watching
	m["api_uptime_sec"] = int64(time.Since(a.started).Seconds())
	m["titles"] = len(a.catalog.All(true))
	if st, err := os.Stat(a.cfg.DBPath); err == nil {
		m["db_bytes"] = st.Size()
	}
	writeJSON(w, 200, m)
}
