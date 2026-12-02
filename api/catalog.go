package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// meta.json, который пишет scripts/prepare.py в media/<id>/meta.json
type MetaFile struct {
	ID            string     `json:"id"`
	Type          string     `json:"type"` // film | series | cartoon
	Title         string     `json:"title"`
	OriginalTitle string     `json:"original_title"`
	Year          int        `json:"year"`
	Description   string     `json:"description"`
	Genre         string     `json:"genre"`
	Duration      float64    `json:"duration"`
	Language      string     `json:"language"`
	Source        string     `json:"source"`
	License       string     `json:"license"`
	HLS           string     `json:"hls"`
	Subtitles     []Subtitle `json:"subtitles"`
	Episodes      []MetaEp   `json:"episodes"`
}

type MetaEp struct {
	Season    int        `json:"season"`
	Num       int        `json:"num"`
	Title     string     `json:"title"`
	Dir       string     `json:"dir"`
	Duration  float64    `json:"duration"`
	HLS       string     `json:"hls"`
	Subtitles []Subtitle `json:"subtitles"`
}

type Subtitle struct {
	Lang  string `json:"lang"`
	Label string `json:"label"`
	File  string `json:"file"`               // WebVTT для <track> (hls.js)
	HLS   string `json:"playlist,omitempty"` // плейлист субтитров (нативный HLS)
}

// --- модели API ---

type TitleSummary struct {
	ID            string `json:"id"`
	Kind          string `json:"kind"`
	Title         string `json:"title"`
	OriginalTitle string `json:"original_title,omitempty"`
	Year          int    `json:"year"`
	Genre         string `json:"genre"`
	Duration      int    `json:"duration"`
	Description   string `json:"description"`
	EpisodesCount int    `json:"episodes_count,omitempty"`
}

type Episode struct {
	ID        string     `json:"id"`
	Season    int        `json:"season"`
	Num       int        `json:"num"`
	Title     string     `json:"title"`
	Duration  int        `json:"duration"`
	HLS       string     `json:"hls"`
	Subtitles []Subtitle `json:"subtitles"`
}

type TitleFull struct {
	TitleSummary
	Language  string     `json:"language"`
	Source    string     `json:"source"`
	License   string     `json:"license"`
	HLS       string     `json:"hls,omitempty"`
	Subtitles []Subtitle `json:"subtitles"`
	Episodes  []Episode  `json:"episodes,omitempty"`
	Hidden    bool       `json:"hidden,omitempty"`
}

var kindOrder = map[string]int{"film": 0, "series": 1, "cartoon": 2}
var kindNames = map[string]string{"film": "Фильмы", "series": "Сериалы", "cartoon": "Мультфильмы"}

type Catalog struct {
	db       *DB
	dir      string
	scanMu   sync.Mutex
	seen     map[string]string // id -> отпечаток meta.json (mtime+size)
	mu       sync.RWMutex
	byID     map[string]*TitleFull // все присутствующие (включая скрытые)
	ordered  []*TitleFull
	lastScan time.Time
}

func NewCatalog(db *DB, dir string) *Catalog {
	return &Catalog{db: db, dir: dir, seen: map[string]string{}, byID: map[string]*TitleFull{}}
}

// Scan читает media/*/meta.json, обновляет таблицы titles/episodes и кеш.
func (c *Catalog) Scan() error {
	c.scanMu.Lock()
	defer c.scanMu.Unlock()

	entries, err := os.ReadDir(c.dir)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	present := map[string]bool{}
	changed := false
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || !slugRe.MatchString(name) {
			continue
		}
		mp := filepath.Join(c.dir, name, "meta.json")
		st, err := os.Stat(mp)
		if err != nil {
			continue
		}
		fp := fmt.Sprintf("%d:%d", st.ModTime().UnixNano(), st.Size())
		if c.seen[name] == fp {
			present[name] = true
			continue
		}
		m, err := c.readMeta(name, mp)
		if err != nil {
			slog.Warn("skip title", "id", name, "err", err)
			continue
		}
		if err := c.upsert(m); err != nil {
			slog.Error("upsert title", "id", name, "err", err)
			continue
		}
		c.seen[name] = fp
		present[name] = true
		changed = true
		slog.Info("catalog: title updated", "id", name, "title", m.Title)
	}
	// Пропавшие папки
	for id := range c.seen {
		if !present[id] {
			delete(c.seen, id)
			changed = true
		}
	}
	if changed || c.lastScan.IsZero() {
		if err := c.markPresent(present); err != nil {
			return err
		}
		if err := c.Reload(); err != nil {
			return err
		}
	}
	c.lastScan = time.Now()
	return nil
}

func (c *Catalog) readMeta(id, p string) (*MetaFile, error) {
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	var m MetaFile
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("meta.json: %w", err)
	}
	m.ID = id
	if m.Title == "" {
		return nil, fmt.Errorf("meta.json: пустое title")
	}
	if _, ok := kindOrder[m.Type]; !ok {
		return nil, fmt.Errorf("meta.json: type должен быть film|series|cartoon, а не %q", m.Type)
	}
	if len(m.Episodes) == 0 {
		if m.HLS == "" {
			m.HLS = "master.m3u8"
		}
		if !fileExists(filepath.Join(c.dir, id, m.HLS)) {
			return nil, fmt.Errorf("нет %s", m.HLS)
		}
	} else {
		for i := range m.Episodes {
			ep := &m.Episodes[i]
			if ep.Season == 0 {
				ep.Season = 1
			}
			if ep.Dir == "" {
				ep.Dir = fmt.Sprintf("e%02d", ep.Num)
			}
			if ep.HLS == "" {
				ep.HLS = path.Join(ep.Dir, "master.m3u8")
			}
			if !fileExists(filepath.Join(c.dir, id, ep.HLS)) {
				return nil, fmt.Errorf("эпизод %d: нет %s", ep.Num, ep.HLS)
			}
		}
	}
	return &m, nil
}

func subsJSON(s []Subtitle) string {
	if s == nil {
		s = []Subtitle{}
	}
	b, _ := json.Marshal(s)
	return string(b)
}

func (c *Catalog) upsert(m *MetaFile) error {
	tx, err := c.db.W.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	t := now()
	dur := int(m.Duration)
	if len(m.Episodes) > 0 && dur == 0 {
		for _, e := range m.Episodes {
			dur += int(e.Duration)
		}
	}
	_, err = tx.Exec(`INSERT INTO titles(id, kind, name, original_name, year, description, genre, duration_sec, language, source, license, hls, subtitles, present, added_at, updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,1,?,?)
		ON CONFLICT(id) DO UPDATE SET kind=excluded.kind, name=excluded.name, original_name=excluded.original_name,
		  year=excluded.year, description=excluded.description, genre=excluded.genre, duration_sec=excluded.duration_sec,
		  language=excluded.language, source=excluded.source, license=excluded.license, hls=excluded.hls,
		  subtitles=excluded.subtitles, present=1, updated_at=excluded.updated_at`,
		m.ID, m.Type, m.Title, m.OriginalTitle, m.Year, m.Description, m.Genre, dur, m.Language, m.Source, m.License,
		m.HLS, subsJSON(m.Subtitles), t, t)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM episodes WHERE title_id=?`, m.ID); err != nil {
		return err
	}
	for _, e := range m.Episodes {
		_, err := tx.Exec(`INSERT INTO episodes(id, title_id, season, num, name, duration_sec, hls, subtitles) VALUES(?,?,?,?,?,?,?,?)`,
			m.ID+"/"+e.Dir, m.ID, e.Season, e.Num, e.Title, int(e.Duration), e.HLS, subsJSON(e.Subtitles))
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (c *Catalog) markPresent(present map[string]bool) error {
	rows, err := c.db.R.Query(`SELECT id FROM titles WHERE present=1`)
	if err != nil {
		return err
	}
	var gone []string
	for rows.Next() {
		var id string
		_ = rows.Scan(&id)
		if !present[id] {
			gone = append(gone, id)
		}
	}
	rows.Close()
	for _, id := range gone {
		slog.Info("catalog: title removed from media", "id", id)
		if _, err := c.db.W.Exec(`UPDATE titles SET present=0 WHERE id=?`, id); err != nil {
			return err
		}
	}
	return nil
}

// Reload строит кеш каталога из БД (после сканирования или скрытия).
func (c *Catalog) Reload() error {
	rows, err := c.db.R.Query(`SELECT id, kind, name, original_name, year, description, genre, duration_sec, language, source, license, hls, subtitles, hidden
		FROM titles WHERE present=1`)
	if err != nil {
		return err
	}
	byID := map[string]*TitleFull{}
	for rows.Next() {
		t := &TitleFull{}
		var subs string
		var hidden int
		if err := rows.Scan(&t.ID, &t.Kind, &t.Title, &t.OriginalTitle, &t.Year, &t.Description, &t.Genre, &t.Duration,
			&t.Language, &t.Source, &t.License, &t.HLS, &subs, &hidden); err != nil {
			rows.Close()
			return err
		}
		t.Hidden = hidden == 1
		_ = json.Unmarshal([]byte(subs), &t.Subtitles)
		t.Subtitles = absSubs(t.ID, t.Subtitles)
		if t.HLS != "" {
			t.HLS = mediaURL(t.ID, t.HLS)
		}
		byID[t.ID] = t
	}
	rows.Close()

	erows, err := c.db.R.Query(`SELECT id, title_id, season, num, name, duration_sec, hls, subtitles FROM episodes ORDER BY title_id, season, num`)
	if err != nil {
		return err
	}
	for erows.Next() {
		var e Episode
		var tid, subs string
		if err := erows.Scan(&e.ID, &tid, &e.Season, &e.Num, &e.Title, &e.Duration, &e.HLS, &subs); err != nil {
			erows.Close()
			return err
		}
		t, ok := byID[tid]
		if !ok {
			continue
		}
		_ = json.Unmarshal([]byte(subs), &e.Subtitles)
		e.Subtitles = absSubs(tid, e.Subtitles)
		e.HLS = mediaURL(tid, e.HLS)
		t.Episodes = append(t.Episodes, e)
	}
	erows.Close()

	ordered := make([]*TitleFull, 0, len(byID))
	for _, t := range byID {
		t.EpisodesCount = len(t.Episodes)
		ordered = append(ordered, t)
	}
	sort.Slice(ordered, func(i, j int) bool {
		a, b := ordered[i], ordered[j]
		if kindOrder[a.Kind] != kindOrder[b.Kind] {
			return kindOrder[a.Kind] < kindOrder[b.Kind]
		}
		return strings.ToLower(a.Title) < strings.ToLower(b.Title)
	})
	c.mu.Lock()
	c.byID, c.ordered = byID, ordered
	c.mu.Unlock()
	return nil
}

func mediaURL(id, rel string) string { return "/media/" + id + "/" + strings.TrimPrefix(rel, "/") }

func absSubs(id string, s []Subtitle) []Subtitle {
	out := make([]Subtitle, 0, len(s))
	for _, x := range s {
		if x.File != "" {
			x.File = mediaURL(id, x.File)
		}
		if x.HLS != "" {
			x.HLS = mediaURL(id, x.HLS)
		}
		out = append(out, x)
	}
	return out
}

// Get возвращает тайтл (includeHidden — для админки).
func (c *Catalog) Get(id string, includeHidden bool) (*TitleFull, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	t, ok := c.byID[id]
	if !ok || (t.Hidden && !includeHidden) {
		return nil, false
	}
	return t, true
}

func (c *Catalog) All(includeHidden bool) []*TitleFull {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]*TitleFull, 0, len(c.ordered))
	for _, t := range c.ordered {
		if t.Hidden && !includeHidden {
			continue
		}
		out = append(out, t)
	}
	return out
}

func (c *Catalog) SetHidden(id string, hidden bool) error {
	h := 0
	if hidden {
		h = 1
	}
	res, err := c.db.W.Exec(`UPDATE titles SET hidden=?, updated_at=? WHERE id=?`, h, now(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return c.Reload()
}

// Rescan — принудительное полное пересканирование.
func (c *Catalog) Rescan() error {
	c.scanMu.Lock()
	c.seen = map[string]string{}
	c.scanMu.Unlock()
	return c.Scan()
}
