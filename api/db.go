package main

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

// DB: один писатель (SQLite допускает одного писателя) и пул читателей.
// WAL + synchronous=FULL: закоммиченная транзакция переживает отключение питания.
type DB struct {
	W *sql.DB
	R *sql.DB
}

const schema = `
CREATE TABLE IF NOT EXISTS devices(
  id          TEXT PRIMARY KEY,
  user_agent  TEXT NOT NULL DEFAULT '',
  first_ip    TEXT NOT NULL DEFAULT '',
  last_ip     TEXT NOT NULL DEFAULT '',
  first_seen  INTEGER NOT NULL,
  last_seen   INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS titles(
  id             TEXT PRIMARY KEY,
  kind           TEXT NOT NULL,             -- film | series | cartoon
  name           TEXT NOT NULL,
  original_name  TEXT NOT NULL DEFAULT '',
  year           INTEGER NOT NULL DEFAULT 0,
  description    TEXT NOT NULL DEFAULT '',
  genre          TEXT NOT NULL DEFAULT '',
  duration_sec   INTEGER NOT NULL DEFAULT 0,
  language       TEXT NOT NULL DEFAULT '',
  source         TEXT NOT NULL DEFAULT '',
  license        TEXT NOT NULL DEFAULT '',
  hls            TEXT NOT NULL DEFAULT '',
  subtitles      TEXT NOT NULL DEFAULT '[]', -- JSON
  hidden         INTEGER NOT NULL DEFAULT 0,
  present        INTEGER NOT NULL DEFAULT 1,  -- папка есть в media
  added_at       INTEGER NOT NULL,
  updated_at     INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS episodes(
  id            TEXT PRIMARY KEY,             -- <title_id>/<dir>
  title_id      TEXT NOT NULL,
  season        INTEGER NOT NULL DEFAULT 1,
  num           INTEGER NOT NULL,
  name          TEXT NOT NULL DEFAULT '',
  duration_sec  INTEGER NOT NULL DEFAULT 0,
  hls           TEXT NOT NULL,
  subtitles     TEXT NOT NULL DEFAULT '[]'
);
CREATE INDEX IF NOT EXISTS episodes_title ON episodes(title_id, season, num);

CREATE TABLE IF NOT EXISTS trips(
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  name        TEXT NOT NULL DEFAULT '',
  started_at  INTEGER NOT NULL,
  ended_at    INTEGER
);

-- Один просмотр = устройство x фильм/серия x рейс (0 = вне рейса)
CREATE TABLE IF NOT EXISTS views(
  id            INTEGER PRIMARY KEY AUTOINCREMENT,
  device_id     TEXT NOT NULL,
  title_id      TEXT NOT NULL,
  episode_id    TEXT NOT NULL DEFAULT '',
  trip_id       INTEGER NOT NULL DEFAULT 0,
  started_at    INTEGER NOT NULL,
  updated_at    INTEGER NOT NULL,
  position_sec  REAL NOT NULL DEFAULT 0,
  duration_sec  REAL NOT NULL DEFAULT 0,
  watched_sec   REAL NOT NULL DEFAULT 0,
  completed     INTEGER NOT NULL DEFAULT 0,
  UNIQUE(device_id, title_id, episode_id, trip_id)
);
CREATE INDEX IF NOT EXISTS views_device ON views(device_id, updated_at);
CREATE INDEX IF NOT EXISTS views_trip ON views(trip_id, title_id);

CREATE TABLE IF NOT EXISTS events(
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  ts          INTEGER NOT NULL,
  device_id   TEXT NOT NULL DEFAULT '',
  ip          TEXT NOT NULL DEFAULT '',
  type        TEXT NOT NULL,
  title_id    TEXT NOT NULL DEFAULT '',
  episode_id  TEXT NOT NULL DEFAULT '',
  trip_id     INTEGER NOT NULL DEFAULT 0,
  data        TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS events_trip ON events(trip_id, type);
CREATE INDEX IF NOT EXISTS events_ts ON events(ts);

-- IP, прошедшие портал (переживают перезапуск)
CREATE TABLE IF NOT EXISTS portal_passes(
  ip         TEXT PRIMARY KEY,
  device_id  TEXT NOT NULL DEFAULT '',
  mac        TEXT NOT NULL DEFAULT '',
  until      INTEGER NOT NULL
);
`

func OpenDB(path string) (*DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	dsn := fmt.Sprintf("file:%s?_journal_mode=WAL&_synchronous=FULL&_busy_timeout=5000&_txlock=immediate", path)
	w, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, err
	}
	w.SetMaxOpenConns(1)
	w.SetConnMaxIdleTime(0)
	if _, err := w.Exec(schema); err != nil {
		w.Close()
		return nil, fmt.Errorf("schema: %w", err)
	}
	// После внезапного отключения питания: проверка целостности при старте
	var ic string
	if err := w.QueryRow("PRAGMA quick_check").Scan(&ic); err != nil || ic != "ok" {
		w.Close()
		return nil, fmt.Errorf("sqlite quick_check: %v %s", err, ic)
	}
	r, err := sql.Open("sqlite3", fmt.Sprintf("file:%s?_journal_mode=WAL&_busy_timeout=5000&_query_only=1", path))
	if err != nil {
		w.Close()
		return nil, err
	}
	r.SetMaxOpenConns(4)
	return &DB{W: w, R: r}, nil
}

func (d *DB) Close() {
	// Перенести WAL в основной файл при штатной остановке
	_, _ = d.W.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	d.R.Close()
	d.W.Close()
}

func now() int64 { return time.Now().Unix() }
