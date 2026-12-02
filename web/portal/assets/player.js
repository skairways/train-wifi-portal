/* Плеер: hls.js (light) или нативный HLS на iOS. Качество, субтитры, прогресс каждые 15 с, учёт остановок. */
(function () {
  'use strict';
  var TP = window.TP;
  var SAVE_EVERY = 15000;
  var video, hls = null, title, episode, nextEp = null, dev;
  var watched = 0, lastT = null, playing = false, started = false;
  var stallAt = null, seeking = false;
  var useNative = TP.isIOS || !(window.MediaSource || window.ManagedMediaSource);

  function $(s) { return document.querySelector(s); }

  function send(useBeacon) {
    if (!dev || !video || !isFinite(video.currentTime)) return;
    var body = {
      device_id: dev, title_id: title.id, episode_id: episode ? episode.id : '',
      position: Math.round(video.currentTime * 10) / 10,
      duration: isFinite(video.duration) ? Math.round(video.duration * 10) / 10 : 0,
      watched: Math.round(watched * 10) / 10
    };
    var w = watched; watched = 0;
    if (useBeacon) { TP.beacon('/api/progress', body); return; }
    TP.api('/api/progress', { method: 'POST', body: body }).catch(function () { watched += w; });
  }
  function ev(type, data) {
    TP.beacon('/api/events', { device_id: dev, type: type, title_id: title.id, episode_id: episode ? episode.id : '', data: data || {} });
  }

  function loadScript(src) {
    return new Promise(function (ok, fail) {
      var s = document.createElement('script'); s.src = src; s.onload = ok; s.onerror = fail; document.head.appendChild(s);
    });
  }

  // ---------- субтитры ----------
  function subsList() { return (episode ? episode.subtitles : title.subtitles) || []; }
  function applySubs(lang) {
    var tracks = video.textTracks;
    for (var i = 0; i < tracks.length; i++) {
      var t = tracks[i];
      if (t.kind !== 'subtitles' && t.kind !== 'captions') continue;
      t.mode = lang && t.language === lang ? 'showing' : 'disabled';
    }
  }
  function initSubs() {
    var list = subsList(), sel = $('#subs');
    if (!list.length) { sel.parentNode.classList.add('hidden'); return; }
    if (!useNative) {
      // hls.js light не читает субтитры из манифеста — подключаем WebVTT как <track>
      list.forEach(function (s) {
        var tr = document.createElement('track');
        tr.kind = 'subtitles'; tr.src = s.file; tr.srclang = s.lang; tr.label = s.label;
        video.appendChild(tr);
      });
    }
    sel.innerHTML = '<option value="">Выкл</option>' + list.map(function (s) {
      return '<option value="' + TP.esc(s.lang) + '">' + TP.esc(s.label) + '</option>';
    }).join('');
    var saved = null;
    try { saved = localStorage.getItem('tp_subs'); } catch (e) {}
    var def = saved !== null ? saved : (title.language !== 'ru' && list.some(function (s) { return s.lang === 'ru'; }) ? 'ru' : '');
    if (def && !list.some(function (s) { return s.lang === def; })) def = '';
    sel.value = def;
    var apply = function () { applySubs(sel.value); };
    video.textTracks.addEventListener && video.textTracks.addEventListener('addtrack', apply);
    video.addEventListener('loadedmetadata', apply);
    apply();
    sel.addEventListener('change', function () {
      try { localStorage.setItem('tp_subs', sel.value); } catch (e) {}
      apply(); ev('subtitles', { lang: sel.value });
    });
  }

  // ---------- качество ----------
  function initQuality(master) {
    var sel = $('#quality');
    if (hls) {
      var fill = function () {
        sel.innerHTML = '<option value="-1">Авто</option>' + hls.levels.map(function (l, i) {
          var u = String((Array.isArray(l.url) ? l.url[0] : l.url) || l.uri || ''), m = u.match(/\/v(\d+)\//);
          return '<option value="' + i + '">' + (m ? m[1] : (l.height || '?')) + 'p</option>';
        }).join('');
      };
      hls.on(window.Hls.Events.MANIFEST_PARSED, fill);
      sel.addEventListener('change', function () {
        hls.currentLevel = parseInt(sel.value, 10);
        ev('quality', { level: sel.value });
      });
    } else {
      // Нативный HLS: выбор варианта подменой источника с сохранением позиции
      var base = master.replace(/master\.m3u8$/, '');
      sel.innerHTML = '<option value="">Авто</option><option value="v720/index.m3u8">720p</option><option value="v480/index.m3u8">480p</option>';
      sel.addEventListener('change', function () {
        var t = video.currentTime, wasPlaying = !video.paused;
        video.src = sel.value ? base + sel.value : master;
        var restore = function () { video.removeEventListener('loadedmetadata', restore); try { video.currentTime = t; } catch (e) {} if (wasPlaying) video.play().catch(function () {}); };
        video.addEventListener('loadedmetadata', restore);
        ev('quality', { level: sel.value || 'auto' });
      });
    }
  }

  // ---------- позиция ----------
  function resume(pos) {
    if (!pos) return;
    var done = false;
    var seek = function () {
      if (done || !isFinite(video.duration)) return;
      if (pos > 10 && pos < video.duration - 20) { try { video.currentTime = pos; done = true; TP.toast('Продолжаем с ' + TP.clock(pos)); } catch (e) {} }
      else done = true;
    };
    video.addEventListener('loadedmetadata', seek);
    video.addEventListener('canplay', seek);
  }

  function bindTracking() {
    video.addEventListener('timeupdate', function () {
      var t = video.currentTime;
      if (playing && lastT !== null && !seeking) {
        var d = t - lastT;
        if (d > 0 && d < 2) watched += d;
      }
      lastT = t;
    });
    video.addEventListener('playing', function () {
      playing = true;
      if (!started) { started = true; ev('play', { native: useNative }); }
      if (stallAt) {
        var d = (Date.now() - stallAt) / 1000; stallAt = null;
        if (d >= 0.5) ev('stall', { duration: Math.round(d * 10) / 10, at: Math.round(video.currentTime) });
      }
    });
    video.addEventListener('waiting', function () { if (started && !seeking) stallAt = Date.now(); });
    video.addEventListener('seeking', function () { seeking = true; stallAt = null; });
    video.addEventListener('seeked', function () { seeking = false; lastT = video.currentTime; });
    video.addEventListener('pause', function () { playing = false; send(false); });
    video.addEventListener('ended', function () {
      playing = false; send(false); ev('ended');
      if (nextEp) $('#next').classList.remove('hidden');
    });
    video.addEventListener('error', function () {
      var e = video.error; ev('error', { code: e && e.code, native: useNative });
    });
    setInterval(function () { if (playing || watched > 0) send(false); }, SAVE_EVERY);
    document.addEventListener('visibilitychange', function () { if (document.visibilityState === 'hidden') send(true); });
    window.addEventListener('pagehide', function () { send(true); });
  }

  function start(src) {
    if (useNative) {
      video.src = src;
      initQuality(src);
      return Promise.resolve();
    }
    return loadScript('/vendor/hls.light.min.js').then(function () {
      if (!window.Hls || !window.Hls.isSupported()) { useNative = true; video.src = src; initQuality(src); return; }
      hls = new window.Hls({
        maxBufferLength: 30, maxMaxBufferLength: 60, backBufferLength: 30,
        capLevelToPlayerSize: true, startLevel: -1, abrEwmaDefaultEstimate: 3000000
      });
      var recover = 0;
      hls.on(window.Hls.Events.ERROR, function (_, d) {
        if (!d.fatal) return;
        ev('error', { type: d.type, details: d.details });
        if (recover++ > 5) { TP.toast('Ошибка воспроизведения'); return; }
        if (d.type === window.Hls.ErrorTypes.NETWORK_ERROR) setTimeout(function () { hls.startLoad(); }, 1000);
        else if (d.type === window.Hls.ErrorTypes.MEDIA_ERROR) hls.recoverMediaError();
      });
      initQuality(src);
      hls.loadSource(src);
      hls.attachMedia(video);
    });
  }

  function init() {
    video = $('#video');
    var id = TP.qs('id'), epId = TP.qs('ep');
    TP.ready.then(function (d) {
      if (!TP.guardPortal(d)) return;
      dev = d.device_id;
      return Promise.all([TP.api('/api/titles/' + encodeURIComponent(id)),
        TP.api('/api/progress?device_id=' + dev + '&title_id=' + encodeURIComponent(id)).catch(function () { return { items: [] }; })]);
    }).then(function (res) {
      if (!res) return;
      title = res[0];
      var src = title.hls;
      if (title.episodes && title.episodes.length) {
        var idx = Math.max(0, title.episodes.findIndex(function (e) { return e.id === epId; }));
        episode = title.episodes[idx];
        nextEp = title.episodes[idx + 1] || null;
        src = episode.hls;
      }
      document.title = title.title + (episode ? ' — серия ' + episode.num : '');
      $('#title').textContent = title.title;
      $('#sub').textContent = episode ? 'Серия ' + episode.num + (episode.title ? ': ' + episode.title : '') : [title.year, title.genre].filter(Boolean).join(' · ');
      $('#back').href = '/title?id=' + encodeURIComponent(title.id);
      if (nextEp) {
        var n = $('#next');
        n.href = '/watch?id=' + encodeURIComponent(title.id) + '&ep=' + encodeURIComponent(nextEp.id);
        n.textContent = '▶ Следующая серия: ' + nextEp.num;
      }
      var p = (res[1].items || []).filter(function (x) { return x.episode_id === (episode ? episode.id : ''); })[0];
      if (p && !p.completed) resume(p.position);
      bindTracking();
      initSubs();
      return start(src);
    }).catch(function (e) {
      $('#title').textContent = e && e.status === 404 ? 'Фильм не найден' : 'Ошибка загрузки';
    });
  }

  document.addEventListener('DOMContentLoaded', init);
})();
