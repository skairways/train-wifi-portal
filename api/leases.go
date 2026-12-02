package main

import (
	"bufio"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Leases читает файл аренды dnsmasq: "<expiry> <mac> <ip> <hostname> <client-id>".
// Перечитывается только при изменении mtime.
type Leases struct {
	path  string
	mu    sync.Mutex
	mtime time.Time
	size  int64
	byIP  map[string]lease
}

type lease struct {
	Expiry int64
	MAC    string
	IP     string
	Host   string
}

func NewLeases(path string) *Leases { return &Leases{path: path, byIP: map[string]lease{}} }

func (l *Leases) refresh() {
	st, err := os.Stat(l.path)
	if err != nil {
		l.byIP = map[string]lease{}
		l.mtime = time.Time{}
		return
	}
	if st.ModTime().Equal(l.mtime) && st.Size() == l.size {
		return
	}
	f, err := os.Open(l.path)
	if err != nil {
		return
	}
	defer f.Close()
	m := map[string]lease{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fs := strings.Fields(sc.Text())
		if len(fs) < 3 {
			continue
		}
		exp, _ := strconv.ParseInt(fs[0], 10, 64)
		le := lease{Expiry: exp, MAC: strings.ToLower(fs[1]), IP: fs[2]}
		if len(fs) > 3 && fs[3] != "*" {
			le.Host = fs[3]
		}
		m[le.IP] = le
	}
	l.byIP = m
	l.mtime = st.ModTime()
	l.size = st.Size()
}

// Available — есть ли файл аренды (на Mac в режиме разработки его нет).
func (l *Leases) Available() bool {
	_, err := os.Stat(l.path)
	return err == nil
}

// MACFor возвращает MAC текущей аренды IP ("" если неизвестно).
func (l *Leases) MACFor(ip string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.refresh()
	le, ok := l.byIP[ip]
	if !ok || (le.Expiry != 0 && le.Expiry < time.Now().Unix()) {
		return ""
	}
	return le.MAC
}

// Active — число действующих аренд (активные клиенты).
func (l *Leases) Active() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.refresh()
	n, t := 0, time.Now().Unix()
	for _, le := range l.byIP {
		if le.Expiry == 0 || le.Expiry > t {
			n++
		}
	}
	return n
}
