(function () {
  'use strict';
  var base = location.pathname.replace(/[^/]*$/, ''); // /<ADMIN_PATH>/
  var $ = function (s) { return document.querySelector(s); };
  var monTimer = null, statTimer = null;

  function api(path, opts) {
    opts = opts || {};
    var init = { method: opts.method || 'GET', credentials: 'same-origin', headers: {} };
    if (opts.body !== undefined) { init.body = JSON.stringify(opts.body); init.headers['Content-Type'] = 'application/json'; }
    return fetch(base + 'api/' + path, init).then(function (r) {
      return r.json().catch(function () { return {}; }).then(function (j) {
        if (r.status === 401 && path !== 'login') { showLogin(); throw new Error('unauthorized'); }
        if (!r.ok) throw new Error(j.error || ('HTTP ' + r.status));
        return j;
      });
    });
  }
  function esc(s) { return String(s == null ? '' : s).replace(/[&<>"]/g, function (c) { return { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;' }[c]; }); }
  function fmtTime(ts) { return ts ? new Date(ts * 1000).toLocaleString('ru-RU') : ''; }
  function fmtUp(s) { var d = Math.floor(s / 86400), h = Math.floor(s % 86400 / 3600), m = Math.floor(s % 3600 / 60); return (d ? d + 'д ' : '') + h + 'ч ' + m + 'м'; }
  function pct(x) { return (Math.round(x * 1000) / 10) + '%'; }
  function tile(v, l, cls) { return '<div class="tile ' + (cls || '') + '"><div class="v">' + esc(v) + '</div><div class="l">' + esc(l) + '</div></div>'; }

  function showLogin() {
    $('#app').classList.add('hidden'); $('#login').classList.remove('hidden');
    clearInterval(monTimer); clearInterval(statTimer);
    setTimeout(function () { $('#password').focus(); }, 50);
  }
  function showApp() {
    $('#login').classList.add('hidden'); $('#app').classList.remove('hidden');
    loadTrips().then(loadStats); loadMonitor();
    monTimer = setInterval(loadMonitor, 5000);
    statTimer = setInterval(loadStats, 15000);
  }

  $('#login-form').addEventListener('submit', function (e) {
    e.preventDefault();
    $('#login-err').textContent = '';
    api('login', { method: 'POST', body: { password: $('#password').value } })
      .then(function () { $('#password').value = ''; showApp(); })
      .catch(function (err) { $('#login-err').textContent = err.message; });
  });
  $('#logout').addEventListener('click', function () { api('logout', { method: 'POST' }).finally(showLogin); });

  // ---------- рейсы ----------
  var current = 0;
  function loadTrips() {
    return api('trips').then(function (r) {
      current = r.current;
      var sel = $('#scope'), keep = sel.value;
      sel.innerHTML = '<option value="all">За всё время</option>' + r.trips.map(function (t) {
        return '<option value="' + t.id + '">' + (t.active ? '● ' : '') + '#' + t.id + ' ' + esc(t.name) + ' — ' + fmtTime(t.started_at) + '</option>';
      }).join('');
      sel.value = keep && sel.querySelector('option[value="' + keep + '"]') ? keep : (current ? String(current) : 'all');
      var cur = r.trips.filter(function (t) { return t.active; })[0];
      $('#trip-start-box').classList.toggle('hidden', !!cur);
      $('#trip-stop-box').classList.toggle('hidden', !cur);
      var b = $('#trip-badge');
      if (cur) { b.textContent = 'идёт рейс #' + cur.id; b.classList.add('on'); $('#trip-current').innerHTML = '<b>#' + cur.id + ' ' + esc(cur.name) + '</b><br><span class="muted">начат ' + fmtTime(cur.started_at) + '</span>'; }
      else { b.textContent = 'рейс не идёт'; b.classList.remove('on'); }
      updateExport();
    });
  }
  $('#trip-start').addEventListener('click', function () {
    api('trips/start', { method: 'POST', body: { name: $('#trip-name').value } })
      .then(function () { $('#trip-name').value = ''; return loadTrips(); }).then(loadStats).catch(function (e) { alert(e.message); });
  });
  $('#trip-stop').addEventListener('click', function () {
    if (!confirm('Завершить текущий рейс?')) return;
    api('trips/stop', { method: 'POST' }).then(loadTrips).then(loadStats).catch(function (e) { alert(e.message); });
  });
  $('#scope').addEventListener('change', function () { updateExport(); loadStats(); });

  function scopeQ() { return 'trip=' + encodeURIComponent($('#scope').value); }
  function updateExport() {
    ['titles', 'views', 'events'].forEach(function (k) { $('#exp-' + k).href = base + 'api/export.csv?type=' + k + '&' + scopeQ(); });
  }

  // ---------- статистика ----------
  function loadStats() {
    return api('stats?' + scopeQ()).then(function (r) {
      var s = r.summary;
      $('#summary').innerHTML =
        tile(s.unique_devices, 'уникальных устройств') +
        tile(s.views, 'просмотров') +
        tile(s.watching_devices, 'устройств смотрели') +
        tile(Math.round(s.minutes), 'минут просмотра') +
        tile(pct(s.completion_rate), 'доля досмотревших') +
        tile(s.portal_accepts, 'нажали «Продолжить»') +
        tile(s.leases_available ? s.active_clients : '—', 'активных клиентов (DHCP)') +
        tile(s.watching_now, 'смотрят сейчас', s.watching_now ? 'good' : '') +
        tile(s.stalls_over_2s, 'остановок > 2 с', s.stalls_over_2s ? 'bad' : 'good') +
        tile(s.stalls, 'всего подгрузок') +
        tile(s.playback_errors, 'ошибок плеера', s.playback_errors ? 'warn' : '') +
        tile(s.multi_uuid_ips, 'IP с >1 UUID', s.multi_uuid_ips ? 'warn' : '') +
        tile(s.mini_browser_visits, 'визитов из мини-браузера');
      $('#scope-note').textContent = r.trip ? ('Рейс #' + r.trip.id + ': ' + fmtTime(r.trip.started_at) + ' — ' + (r.trip.ended_at ? fmtTime(r.trip.ended_at) : 'идёт')) : 'Все данные с момента установки.';
      var kinds = { film: 'Фильм', series: 'Сериал', cartoon: 'Мульт' };
      $('#titles').innerHTML = r.titles.map(function (t) {
        return '<tr class="' + (t.hidden ? 'hid' : '') + '"><td>' + esc(t.title) + ' <span class="muted small">' + esc(t.id) + '</span></td><td>' + (kinds[t.kind] || t.kind) +
          '</td><td class="r">' + t.views + '</td><td class="r">' + t.devices + '</td><td class="r">' + Math.round(t.minutes) +
          '</td><td class="r">' + (t.views ? pct(t.completion_rate) : '—') + '</td><td>' +
          (t.kind === '?' ? '' : '<button class="btn ghost" data-id="' + esc(t.id) + '" data-hidden="' + (t.hidden ? '1' : '') + '">' + (t.hidden ? 'Показать' : 'Скрыть') + '</button>') + '</td></tr>';
      }).join('') || '<tr><td colspan="7" class="muted">Каталог пуст</td></tr>';
    }).catch(function (e) { if (e.message !== 'unauthorized') $('#scope-note').textContent = e.message; });
  }
  $('#titles').addEventListener('click', function (e) {
    var b = e.target.closest('button[data-id]'); if (!b) return;
    b.disabled = true;
    api('titles/' + encodeURIComponent(b.dataset.id) + '/visibility', { method: 'POST', body: { hidden: !b.dataset.hidden } })
      .then(loadStats).catch(function (err) { alert(err.message); b.disabled = false; });
  });
  $('#rescan').addEventListener('click', function () {
    var b = this; b.disabled = true;
    api('rescan', { method: 'POST' }).then(function (r) { b.textContent = 'Найдено: ' + r.titles; return loadStats(); })
      .catch(function (e) { alert(e.message); }).finally(function () { setTimeout(function () { b.disabled = false; b.textContent = 'Пересканировать media'; }, 2000); });
  });

  // ---------- мониторинг ----------
  function loadMonitor() {
    api('monitor').then(function (m) {
      var t = m.cpu_temp_c, load = m.load || [];
      var free = m.disk_media_free_pct;
      $('#monitor').innerHTML =
        tile(t != null ? t + '°C' : 'н/д', 'температура CPU', t >= 85 ? 'bad' : t >= 70 ? 'warn' : '') +
        tile(load.length ? load[0].toFixed(2) : '—', 'нагрузка (1 мин) / ' + m.cpus + ' ядер', load[0] > m.cpus ? 'warn' : '') +
        tile(m.disk_media_free_gb != null ? m.disk_media_free_gb + ' ГБ' : '—', 'свободно на SSD' + (free != null ? ' (' + free + '%)' : ''), free < 10 ? 'bad' : '') +
        tile(m.leases_available ? m.active_clients : '—', 'клиентов (DHCP)') +
        tile(m.watching_now, 'смотрят сейчас') +
        tile(m.mem_available_mb != null ? Math.round(m.mem_available_mb / 1024 * 10) / 10 + ' ГБ' : '—', 'свободно RAM') +
        tile(m.titles, 'тайтлов в каталоге') +
        tile(fmtUp(m.host_uptime_sec || 0), 'аптайм сервера');
      $('#mon-time').textContent = new Date().toLocaleTimeString('ru-RU');
    }).catch(function () {});
  }

  api('me').then(showApp).catch(showLogin);
})();
