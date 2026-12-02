// Command api — бэкенд Wi-Fi портала для поездов.
//
//	api serve       — HTTP-сервер (по умолчанию)
//	api hashpw      — получить хеш пароля админки (пароль из stdin)
//	api healthcheck — проверка живости для Docker
//	api backup F    — консистентная копия базы (VACUUM INTO), можно на работающей системе
package main

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type Config struct {
	ListenAddr       string
	DBPath           string
	MediaDir         string
	LeasesFile       string
	TrustProxy       bool
	PortalBaseURL    string
	PortalHost       string
	PortalIP         string
	PassTTL          time.Duration
	ScanInterval     time.Duration
	AdminPath        string
	AdminHash        string
	AdminMaxAttempts int
	AdminLockWindow  time.Duration
	StaticDir        string // dev: api сам отдаёт фронтенд и /media (без nginx)
}

func env(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return def
}

func envDur(key string, def time.Duration) time.Duration {
	if v := env(key, ""); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
		slog.Warn("bad duration, using default", "key", key, "value", v)
	}
	return def
}

func envInt(key string, def int) int {
	if v := env(key, ""); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func loadConfig() Config {
	c := Config{
		ListenAddr:       env("LISTEN_ADDR", "127.0.0.1:8081"),
		DBPath:           env("DB_PATH", "./data/portal.db"),
		MediaDir:         env("MEDIA_DIR", "./content/media"),
		LeasesFile:       env("LEASES_FILE", "./data/dnsmasq/dnsmasq.leases"),
		TrustProxy:       env("TRUST_PROXY", "1") == "1",
		PortalBaseURL:    strings.TrimRight(env("PORTAL_BASE_URL", "http://10.10.0.1"), "/"),
		PortalHost:       env("PORTAL_HOST", "portal.lan"),
		PortalIP:         env("PORTAL_IP", "10.10.0.1"),
		PassTTL:          envDur("PORTAL_PASS_TTL", 2*time.Hour),
		ScanInterval:     envDur("CATALOG_SCAN_INTERVAL", 30*time.Second),
		AdminPath:        strings.Trim(env("ADMIN_PATH", "admin"), "/"),
		AdminHash:        env("ADMIN_PASSWORD_HASH", ""),
		AdminMaxAttempts: envInt("ADMIN_MAX_ATTEMPTS", 5),
		AdminLockWindow:  envDur("ADMIN_LOCK_WINDOW", 15*time.Minute),
		StaticDir:        env("STATIC_DIR", ""),
	}
	return c
}

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})))
	cmd := "serve"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	switch cmd {
	case "serve":
		if err := serve(loadConfig()); err != nil {
			slog.Error("fatal", "err", err)
			os.Exit(1)
		}
	case "hashpw":
		hashpwCmd()
	case "healthcheck":
		healthcheckCmd(loadConfig())
	case "backup":
		backupCmd(loadConfig())
	default:
		fmt.Fprintln(os.Stderr, "usage: api [serve|hashpw|healthcheck|backup <файл>]")
		os.Exit(2)
	}
}

func hashpwCmd() {
	var pw string
	if len(os.Args) > 2 {
		pw = os.Args[2]
	} else {
		fmt.Fprint(os.Stderr, "Пароль: ")
		sc := bufio.NewScanner(os.Stdin)
		if sc.Scan() {
			pw = sc.Text()
		}
	}
	pw = strings.TrimRight(pw, "\r\n")
	if len(pw) < 8 {
		fmt.Fprintln(os.Stderr, "пароль должен быть не короче 8 символов")
		os.Exit(1)
	}
	h, err := HashPassword(pw, defaultPBKDF2Iter)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println(h)
}

func healthcheckCmd(c Config) {
	addr := c.ListenAddr
	if strings.HasPrefix(addr, "0.0.0.0:") {
		addr = "127.0.0.1:" + strings.TrimPrefix(addr, "0.0.0.0:")
	}
	cl := http.Client{Timeout: 3 * time.Second}
	resp, err := cl.Get("http://" + addr + "/api/health")
	if err != nil || resp.StatusCode != 200 {
		os.Exit(1)
	}
}

func serve(c Config) error {
	if c.AdminHash == "" {
		slog.Warn("ADMIN_PASSWORD_HASH не задан — вход в админку невозможен (make hashpw)")
	}
	db, err := OpenDB(c.DBPath)
	if err != nil {
		return fmt.Errorf("open db: %w", err)
	}
	defer db.Close()

	app, err := NewApp(c, db)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	app.Start(ctx)

	srv := &http.Server{
		Addr:              c.ListenAddr,
		Handler:           app.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	errCh := make(chan error, 1)
	go func() {
		slog.Info("api listening", "addr", c.ListenAddr, "admin_path", "/"+c.AdminPath+"/", "media", c.MediaDir)
		errCh <- srv.ListenAndServe()
	}()
	select {
	case <-ctx.Done():
	case err := <-errCh:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	}
	shCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shCtx)
	return nil
}

func backupCmd(c Config) {
	dst := ""
	if len(os.Args) > 2 {
		dst = os.Args[2]
	} else {
		dst = filepath.Join(filepath.Dir(c.DBPath), "backups", "portal-"+time.Now().Format("20060102-150405")+".db")
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	db, err := sql.Open("sqlite3", "file:"+c.DBPath+"?_busy_timeout=10000")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer db.Close()
	if _, err := db.Exec("VACUUM INTO ?", dst); err != nil {
		fmt.Fprintln(os.Stderr, "backup:", err)
		os.Exit(1)
	}
	fmt.Println(dst)
}
