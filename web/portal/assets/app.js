/* Общий код портала: устройство, API, мини-браузер, главная и карточка. Без зависимостей. */
(function () {
  'use strict';
  var KEY = 'tp_device';
  var ua = navigator.userAgent || '';

  // --- хранилище (localStorage может быть недоступен в мини-браузере) ---
  function ls() {
    try { localStorage.setItem('__t', '1'); localStorage.removeItem('__t'); return localStorage; } catch (e) { return null; }
  }
  function getId() {
    var s = ls(), id = s ? s.getItem(KEY) : null;
    if (!id) { var m = document.cookie.match(/(?:^|; )tp_device=([0-9a-f-]{36})/); if (m) id = m[1]; }
    return id;
  }
  function setId(id) {
    var s = ls(); if (s) s.setItem(KEY, id);
    document.cookie = 'tp_device=' + id + '; max-age=31536000; path=/; samesite=lax';
  }

  // --- мини-браузер captive portal ---
  var isIOS = /iP(hone|od|ad)/.test(ua) || (navigator.platform === 'MacIntel' && navigator.maxTouchPoints > 1);
  var isAndroid = /Android/.test(ua);
  var mini = (isIOS && !/Safari\//.test(ua)) ||                // CNA iOS: нет токена Safari/
             (isAndroid && /; wv\)/.test(ua)) ||               // Android WebView (CaptivePortalLogin)
             (/Macintosh/.test(ua) && !/Safari\//.test(ua) && !/Firefox|Chrome/.test(ua)); // CNA macOS

  function api(path, opts) {
    opts = opts || {};
    var init = { method: opts.method || 'GET', headers: {}, credentials: 'same-origin', cache: 'no-store' };
    if (opts.body !== undefined) { init.body = JSON.stringify(opts.body); init.headers['Content-Type'] = 'application/json'; }
    return fetch(path, init).then(function (r) {
      if (r.status === 204) return null;
      return r.json().then(function (j) { if (!r.ok) { var e = new Error(j && j.error || r.status); e.status = r.status; throw e; } return j; });
    });
  }
  function beacon(path, body) {
    var data = JSON.stringify(body);
    if (navigator.sendBeacon) { try { if (navigator.sendBeacon(path, data)) return; } catch (e) {} }
    fetch(path, { method: 'POST', body: data, keepalive: true, headers: { 'Content-Type': 'application/json' } }).catch(function () {});
  }

  var ready = api('/api/devices', { method: 'POST', body: { device_id: getId() || '', page: location.pathname, mini_browser: mini } })
    .then(function (r) { setId(r.device_id); return r; })
    .catch(function () { return { device_id: getId(), portal_passed: true }; });

  function esc(s) {
    return String(s == null ? '' : s).replace(/[&<>"']/g, function (c) {
      return { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c];
    });
  }
  function dur(sec) {
    sec = Math.round(sec || 0);
    var h = Math.floor(sec / 3600), m = Math.round((sec % 3600) / 60);
    if (h) return h + ' ч ' + (m ? m + ' мин' : '');
    if (sec < 60) return sec + ' с';
    return m + ' мин';
  }
  function clock(sec) {
    sec = Math.floor(sec || 0);
    var h = Math.floor(sec / 3600), m = Math.floor(sec % 3600 / 60), s = sec % 60;
    return (h ? h + ':' + (m < 10 ? '0' : '') : '') + m + ':' + (s < 10 ? '0' : '') + s;
  }
  function hue(id) { var h = 0; for (var i = 0; i < id.length; i++) h = (h * 31 + id.charCodeAt(i)) % 360; return 'hsl(' + h + ',70%,58%)'; }
  function qs(name) { return new URLSearchParams(location.search).get(name); }
  function $(sel) { return document.querySelector(sel); }
  function toast(msg) {
    var t = document.createElement('div'); t.className = 'toast'; t.textContent = msg; document.body.appendChild(t);
    setTimeout(function () { t.remove(); }, 2600);
  }

  function miniBanner() {
    if (!mini || document.body.getAttribute('data-page') === 'welcome') return;
    var host = location.host || 'portal.lan';
    var browser = isIOS || /Macintosh/.test(ua) ? 'Safari' : 'Chrome';
    var b = document.createElement('div');
    b.className = 'banner';
    b.innerHTML = 'Вы в окне входа в сеть — видео и сохранение просмотра здесь могут не работать. ' +
      '<b>Откройте ' + browser + '</b> и перейдите по адресу:<br><span class="addr">' + esc(host === '10.10.0.1' ? 'portal.lan' : host) + '</span>';
    var top = document.querySelector('.top');
    if (top && top.parentNode) top.parentNode.insertBefore(b, top.nextSibling); else document.body.insertBefore(b, document.body.firstChild);
  }

  // Портал ещё не подтверждён -> на /welcome
  function guardPortal(r) {
    if (r && r.portal_passed === false && location.pathname !== '/welcome') {
      location.replace('/welcome?next=' + encodeURIComponent(location.pathname + location.search));
      return false;
    }
    return true;
  }

  // ---------------- Главная ----------------
  function card(t, extra) {
    var meta = [t.year, t.genre, t.kind === 'series' && t.episodes_count ? t.episodes_count + ' сер.' : dur(t.duration)].filter(Boolean).join(' · ');
    return '<a class="card" style="--hue:' + hue(t.id) + '" href="/title?id=' + encodeURIComponent(t.id) + '">' +
      '<div class="t">' + esc(t.title) + '</div><div><div class="m">' + esc(meta) + '</div>' + (extra || '') + '</div></a>';
  }

  function renderHome() {
    var root = $('#content');
    ready.then(function (dev) {
      if (!guardPortal(dev)) return;
      return Promise.all([api('/api/catalog'), api('/api/progress?device_id=' + dev.device_id).catch(function () { return { items: [] }; })])
        .then(function (res) {
          var cat = res[0], prog = res[1].items || [], html = '';
          if (prog.length) {
            html += '<h2>Продолжить просмотр</h2><div class="grid">';
            prog.slice(0, 8).forEach(function (p) {
              var pct = p.duration ? Math.min(100, p.position * 100 / p.duration) : 0;
              var href = '/watch?id=' + encodeURIComponent(p.title_id) + (p.episode_id ? '&ep=' + encodeURIComponent(p.episode_id) : '');
              var sub = (p.episode_num ? 'Серия ' + p.episode_num + ' · ' : '') + 'осталось ' + dur(p.duration - p.position);
              html += '<a class="card" style="--hue:' + hue(p.title_id) + '" href="' + href + '"><div class="t">' + esc(p.title) +
                '</div><div><div class="m">' + esc(sub) + '</div><div class="bar"><i style="width:' + pct.toFixed(1) + '%"></i></div></div></a>';
            });
            html += '</div>';
          }
          var total = 0;
          cat.sections.forEach(function (s) {
            total += s.items.length;
            html += '<h2 id="' + s.kind + '">' + esc(s.title) + ' <span class="muted small">' + s.items.length + '</span></h2>';
            html += s.items.length ? '<div class="grid">' + s.items.map(function (t) { return card(t); }).join('') + '</div>'
              : '<div class="empty">Скоро здесь появятся ' + esc(s.title.toLowerCase()) + '</div>';
          });
          if (!total) html = '<div class="empty" style="margin-top:20px">Каталог пока пуст</div>';
          root.innerHTML = html;
        });
    }).catch(function () { root.innerHTML = '<div class="empty">Не удалось загрузить каталог. Обновите страницу.</div>'; });
  }

  // ---------------- Карточка ----------------
  function renderTitle() {
    var id = qs('id'), root = $('#content');
    ready.then(function (dev) {
      if (!guardPortal(dev)) return;
      return Promise.all([api('/api/titles/' + encodeURIComponent(id)),
        api('/api/progress?device_id=' + dev.device_id + '&title_id=' + encodeURIComponent(id)).catch(function () { return { items: [] }; })])
        .then(function (res) {
          var t = res[0], prog = {}, last = null;
          (res[1].items || []).forEach(function (p) { prog[p.episode_id] = p; if (!last) last = p; });
          document.title = t.title + ' — Кино в поезде';
          var kinds = { film: 'Фильм', series: 'Сериал', cartoon: 'Мультфильм' };
          var meta = [kinds[t.kind], t.year, t.genre, t.kind === 'series' ? t.episodes.length + ' сер.' : dur(t.duration)].filter(Boolean).join(' · ');
          var html = '<h1>' + esc(t.title) + '</h1>' +
            (t.original_title && t.original_title !== t.title ? '<div class="muted">' + esc(t.original_title) + '</div>' : '') +
            '<div class="meta-line">' + esc(meta) + '</div>';
          var watchHref = '/watch?id=' + encodeURIComponent(t.id), label = 'Смотреть';
          if (t.kind === 'series' && t.episodes.length) {
            var ep = t.episodes[0];
            if (last) {
              var idx = t.episodes.findIndex(function (e) { return e.id === last.episode_id; });
              if (idx >= 0) {
                ep = t.episodes[idx];
                if (last.completed && idx + 1 < t.episodes.length) ep = t.episodes[idx + 1];
                label = (last.completed ? 'Смотреть серию ' : 'Продолжить серию ') + ep.num;
              }
            }
            watchHref += '&ep=' + encodeURIComponent(ep.id);
          } else if (prog[''] && !prog[''].completed && prog[''].position > 10) {
            label = 'Продолжить с ' + clock(prog[''].position);
          }
          html += '<p><a class="btn" href="' + watchHref + '">▶ ' + esc(label) + '</a></p>';
          html += '<p class="desc">' + esc(t.description) + '</p>';
          if (t.kind === 'series') {
            html += '<h2>Серии</h2><ul class="eps">' + t.episodes.map(function (e) {
              var p = prog[e.id], pct = p && p.duration ? Math.min(100, p.position * 100 / p.duration) : 0;
              return '<li><div class="n">' + e.num + '</div><div class="info"><div>' + esc(e.title) + '</div><div class="muted small">' + dur(e.duration) +
                (p && p.completed ? ' · просмотрено' : '') + '</div>' + (pct ? '<div class="bar"><i style="width:' + pct.toFixed(1) + '%"></i></div>' : '') +
                '</div><a class="btn secondary play" href="/watch?id=' + encodeURIComponent(t.id) + '&ep=' + encodeURIComponent(e.id) + '">▶</a></li>';
            }).join('') + '</ul>';
          }
          var subs = (t.subtitles && t.subtitles.length ? t.subtitles : (t.episodes && t.episodes[0] ? t.episodes[0].subtitles : [])) || [];
          html += '<div class="facts">' +
            (subs.length ? '<div>Субтитры: ' + esc(subs.map(function (s) { return s.label; }).join(', ')) + '</div>' : '') +
            '<div>Язык: ' + esc(t.language) + '</div><div>Лицензия: ' + esc(t.license) + '</div><div>Источник: ' + esc(t.source) + '</div></div>';
          root.innerHTML = html;
          api('/api/events', { method: 'POST', body: { device_id: dev.device_id, type: 'open_title', title_id: t.id } }).catch(function () {});
        });
    }).catch(function (e) {
      root.innerHTML = '<div class="empty">' + (e && e.status === 404 ? 'Фильм не найден' : 'Ошибка загрузки') + '. <a href="/">На главную</a></div>';
    });
  }

  // ---------------- Welcome ----------------
  function renderWelcome() {
    var btn = $('#continue'), done = $('#done'), next = qs('next') || '/';
    if (!/^\/[^/]/.test(next) && next !== '/') next = '/';
    if (mini) { $('#mini-hint').classList.remove('hidden'); }
    ready.then(function (r) {
      if (r && r.portal_passed) { btn.textContent = 'Перейти к фильмам'; btn.dataset.passed = '1'; }
    });
    btn.addEventListener('click', function () {
      if (btn.dataset.passed) { location.href = next; return; }
      btn.disabled = true;
      ready.then(function (r) {
        return api('/api/portal/accept', { method: 'POST', body: { device_id: r.device_id } });
      }).then(function () {
        btn.classList.add('hidden');
        done.classList.remove('hidden');
        if (!mini) setTimeout(function () { location.href = next; }, 1200);
      }).catch(function () { btn.disabled = false; toast('Не получилось. Попробуйте ещё раз'); });
    });
  }

  window.TP = { api: api, beacon: beacon, ready: ready, esc: esc, dur: dur, clock: clock, qs: qs, toast: toast,
    isIOS: isIOS, mini: mini, guardPortal: guardPortal };

  document.addEventListener('DOMContentLoaded', function () {
    miniBanner();
    var page = document.body.getAttribute('data-page');
    if (page === 'home') renderHome();
    else if (page === 'title') renderTitle();
    else if (page === 'welcome') renderWelcome();
  });
})();
