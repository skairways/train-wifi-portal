// Нагрузочный тест по ТЗ: 100 клиентов скачивают HLS-сегменты 30 минут по кабелю.
// Критерий: ошибок 0%, задержка выдачи сегмента p95 < 1 с.
//
//   k6 run -e BASE=http://10.10.0.1 tests/k6/hls-load.js
//   k6 run -e BASE=http://10.10.0.1 -e VUS=100 -e DURATION=30m -e VARIANT=v720 tests/k6/hls-load.js
//   docker run --rm -i --network host -v $PWD/tests/k6:/s grafana/k6 run -e BASE=http://10.10.0.1 /s/hls-load.js
//
// Каждый виртуальный клиент ведёт себя как плеер: регистрируется, берёт master и вариант,
// буферизует первые 5 сегментов подряд, дальше качает по сегменту каждые 4 секунды
// и раз в 15 секунд сохраняет прогресс через API.
import http from 'k6/http';
import { check, sleep } from 'k6';
import { Trend, Counter } from 'k6/metrics';

const BASE = (__ENV.BASE || 'http://10.10.0.1').replace(/\/$/, '');
const VARIANT = __ENV.VARIANT || 'v720';
const PREBUFFER = Number(__ENV.PREBUFFER || 5);
const SEGMENTS_PER_ITER = Number(__ENV.SEGMENTS_PER_ITER || 75); // ~5 минут на тайтл, потом следующий

export const options = {
  scenarios: {
    viewers: {
      executor: 'ramping-vus',
      startVUs: 0,
      stages: [
        { duration: __ENV.RAMP || '1m', target: Number(__ENV.VUS || 100) },
        { duration: __ENV.DURATION || '30m', target: Number(__ENV.VUS || 100) },
      ],
      gracefulRampDown: '10s',
    },
  },
  thresholds: {
    http_req_failed: ['rate==0'],
    segment_latency: ['p(95)<1000'],
    checks: ['rate==1'],
  },
  summaryTrendStats: ['avg', 'min', 'med', 'p(90)', 'p(95)', 'p(99)', 'max'],
};

const segLatency = new Trend('segment_latency', true);
const segBytes = new Counter('segment_bytes');

function parsePlaylist(text) {
  const segs = [];
  let dur = 4;
  for (const line of text.split('\n')) {
    const l = line.trim();
    if (l.startsWith('#EXTINF:')) dur = parseFloat(l.slice(8));
    else if (l && !l.startsWith('#')) segs.push({ uri: l, dur });
  }
  return segs;
}

export function setup() {
  const cat = http.get(`${BASE}/api/catalog`).json();
  const items = [];
  for (const sec of cat.sections) {
    for (const t of sec.items) {
      const full = http.get(`${BASE}/api/titles/${t.id}`).json();
      const list = full.episodes && full.episodes.length
        ? full.episodes.map((e) => ({ id: t.id, ep: e.id, hls: e.hls }))
        : [{ id: t.id, ep: '', hls: full.hls }];
      for (const it of list) {
        const master = http.get(BASE + it.hls);
        if (master.status !== 200) continue;
        const variant = master.body.split('\n').map((l) => l.trim()).find((l) => l.startsWith(VARIANT + '/'))
          || master.body.split('\n').map((l) => l.trim()).find((l) => l.endsWith('.m3u8') && !l.startsWith('#'));
        const base = it.hls.replace(/master\.m3u8$/, '');
        const vurl = base + variant;
        const vres = http.get(BASE + vurl);
        if (vres.status !== 200) continue;
        const segs = parsePlaylist(vres.body);
        const vdir = vurl.replace(/index\.m3u8$/, '');
        items.push({ id: it.id, ep: it.ep, master: it.hls, variant: vurl, segs: segs.map((s) => ({ u: vdir + s.uri, d: s.dur })) });
      }
    }
  }
  if (!items.length) throw new Error('Каталог пуст — сначала подготовьте контент');
  console.log(`Тайтлов/серий для теста: ${items.length}, вариант ${VARIANT}`);
  return { items };
}

function uuid() {
  const h = '0123456789abcdef';
  let s = '';
  for (let i = 0; i < 32; i++) s += h[Math.floor(Math.random() * 16)];
  return `${s.slice(0, 8)}-${s.slice(8, 12)}-4${s.slice(13, 16)}-a${s.slice(17, 20)}-${s.slice(20, 32)}`;
}

let device = null;

export default function (data) {
  if (!device) {
    const r = http.post(`${BASE}/api/devices`, JSON.stringify({ device_id: uuid(), page: '/k6' }), { headers: { 'Content-Type': 'application/json' } });
    device = r.status === 200 ? r.json().device_id : uuid();
  }
  const item = data.items[Math.floor(Math.random() * data.items.length)];
  check(http.get(BASE + item.master, { tags: { type: 'playlist' } }), { 'master 200': (r) => r.status === 200 });
  check(http.get(BASE + item.variant, { tags: { type: 'playlist' } }), { 'variant 200': (r) => r.status === 200 });

  const n = item.segs.length;
  let i = n > SEGMENTS_PER_ITER ? Math.floor(Math.random() * (n - SEGMENTS_PER_ITER)) : 0;
  let pos = 0;
  let lastSave = Date.now();
  for (let k = 0; k < Math.min(SEGMENTS_PER_ITER, n); k++, i = (i + 1) % n) {
    const seg = item.segs[i];
    const t0 = Date.now();
    const r = http.get(BASE + seg.u, { responseType: 'none', tags: { type: 'segment' } });
    segLatency.add(r.timings.duration);
    segBytes.add(Number(r.headers['Content-Length'] || 0));
    check(r, { 'segment 200': (x) => x.status === 200 });
    pos += seg.d;
    if (Date.now() - lastSave > 15000) {
      lastSave = Date.now();
      http.post(`${BASE}/api/progress`, JSON.stringify({ device_id: device, title_id: item.id, episode_id: item.ep, position: pos, watched: 15 }),
        { headers: { 'Content-Type': 'application/json' }, tags: { type: 'api' } });
    }
    if (k >= PREBUFFER) {
      const wait = seg.d - (Date.now() - t0) / 1000;
      if (wait > 0) sleep(wait);
    }
  }
}
