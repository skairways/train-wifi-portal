#!/usr/bin/env python3
"""
prepare.py — подготовка контента для Wi-Fi портала: inbox -> HLS.

    content/inbox/<slug>/            <- сюда кладём исходник(и)
        movie.mp4                    фильм / мультфильм: один видеофайл
        e01.mp4 e02.mkv ...          сериал: файлы серий (e01, e02 ... или S01E01)
        ru.srt  en.srt               субтитры (необязательно), для серий: e01.ru.srt
        meta.json                    описание (или content/meta/<slug>.json)

    Можно класть и как угодно: файл прямо в inbox, папку с обычным именем, папки-категории
    films/ cartoons/ series/ (фильмы/ мультфильмы/ сериалы/) — приём (intake) сам переименует
    в slug и создаст meta.json, если его нет.

    content/media/<slug>/            -> результат
        master.m3u8  v720/  v480/  subs/  meta.json

Запуск (одна команда):
    docker compose run --rm prepare            # всё из inbox
    docker compose run --rm prepare --only sintel
    python3 scripts/prepare.py --inbox content/inbox --media content/media --meta content/meta

Каталог в api обновляется сам (пересканирование каждые CATALOG_SCAN_INTERVAL).
Зависимости: ffmpeg/ffprobe; Python 3.8+ (только stdlib).
"""
import argparse
import json
import math
import os
import re
import shutil
import subprocess
import sys
import time
from pathlib import Path

VIDEO_EXT = {".mp4", ".mkv", ".mov", ".avi", ".webm", ".m4v", ".mpg", ".mpeg", ".ts", ".ogv", ".wmv", ".flv", ".m2ts"}
SUB_EXT = {".srt", ".vtt"}
TYPES = {"film", "series", "cartoon"}
SEG = 4  # секунд

# Профили по ТЗ: H.264 Main, AAC 128k stereo, сегменты 4 с, ключевой кадр в начале сегмента
PROFILES = [
    {"name": "720", "w": 1280, "h": 720, "b": 2200, "max": 2500, "buf": 5000},
    {"name": "480", "w": 854, "h": 480, "b": 900, "max": 1000, "buf": 2000},
]
AUDIO_KBPS = 128

LANG_LABELS = {
    "ru": "Русский", "en": "English", "uk": "Українська", "uz": "O'zbekcha", "kk": "Қазақша",
    "de": "Deutsch", "fr": "Français", "es": "Español", "it": "Italiano", "pt": "Português",
    "nl": "Nederlands", "pl": "Polski", "tr": "Türkçe", "zh": "中文", "ja": "日本語",
}
LANG3 = {"rus": "ru", "eng": "en", "ukr": "uk", "uzb": "uz", "kaz": "kk", "ger": "de", "deu": "de", "fre": "fr",
         "fra": "fr", "spa": "es", "ita": "it", "por": "pt", "dut": "nl", "nld": "nl", "pol": "pl", "tur": "tr",
         "chi": "zh", "zho": "zh", "jpn": "ja"}
LANG_WORDS = {"russian": "ru", "rus": "ru", "english": "en", "eng": "en", "ukrainian": "uk"}


class PrepError(Exception):
    pass


def log(msg, *, indent=0):
    print(("  " * indent) + msg, flush=True)


def run(cmd, cwd=None, capture=True):
    p = subprocess.run(cmd, cwd=cwd, stdout=subprocess.PIPE if capture else None,
                       stderr=subprocess.PIPE if capture else None, text=True)
    if p.returncode != 0:
        tail = (p.stderr or "")[-2000:]
        raise PrepError(f"команда завершилась с ошибкой ({p.returncode}): {' '.join(map(str, cmd[:6]))} ...\n{tail}")
    return p.stdout


def ffprobe(path):
    out = run(["ffprobe", "-v", "error", "-print_format", "json", "-show_format", "-show_streams", str(path)])
    return json.loads(out)


def fmt_dur(sec):
    sec = int(sec)
    return f"{sec // 3600}:{sec % 3600 // 60:02d}:{sec % 60:02d}"


# ---------------------------------------------------------------- субтитры

def read_text(p: Path) -> str:
    raw = p.read_bytes()
    for enc in ("utf-8-sig", "cp1251", "latin-1"):
        try:
            return raw.decode(enc)
        except UnicodeDecodeError:
            continue
    return raw.decode("utf-8", "replace")


TS_SRT = re.compile(r"(\d{1,2}):(\d{2}):(\d{2})[,.](\d{1,3})")


def to_vtt_cues(text: str) -> str:
    """SRT или VTT -> тело WebVTT (без заголовка)."""
    text = text.replace("\r\n", "\n").replace("\r", "\n").strip()
    if text.startswith("WEBVTT"):
        # отрезаем заголовок (до первой пустой строки)
        parts = text.split("\n\n", 1)
        text = parts[1] if len(parts) > 1 else ""
    blocks = []
    for block in re.split(r"\n{2,}", text):
        lines = [l for l in block.split("\n")]
        # убрать числовой индекс SRT
        if lines and lines[0].strip().isdigit() and len(lines) > 1 and "-->" in lines[1]:
            lines = lines[1:]
        if not lines or "-->" not in lines[0]:
            continue
        def norm(m):
            h, mi, s, ms = m.groups()
            return f"{int(h):02d}:{mi}:{s}.{ms.ljust(3, '0')}"
        lines[0] = TS_SRT.sub(norm, lines[0])
        # убрать ASS-теги вида {\an8}
        body = [re.sub(r"\{\\[^}]*\}", "", l) for l in lines[1:]]
        blocks.append("\n".join([lines[0]] + body))
    return "\n\n".join(blocks) + "\n"


def detect_lang(name: str):
    stem = name.lower()
    for ext in SUB_EXT:
        if stem.endswith(ext):
            stem = stem[: -len(ext)]
    tokens = re.split(r"[._\-\s]+", stem)
    for t in reversed(tokens):
        if t in LANG_WORDS:
            return LANG_WORDS[t]
        if t in LANG3:
            return LANG3[t]
        if len(t) == 2 and t.isalpha():
            return t
    return None


def write_subtitles(subs, outdir: Path, duration: float, mpegts: int):
    """subs: [(lang, cues_text, label)] -> subs/<lang>.vtt, subs/<lang>_hls.vtt, subs/<lang>.m3u8"""
    result = []
    if not subs:
        return result
    sd = outdir / "subs"
    sd.mkdir(exist_ok=True)
    used = set()
    for lang, cues, label in subs:
        key = lang
        i = 2
        while key in used:
            key = f"{lang}{i}"
            i += 1
        used.add(key)
        (sd / f"{key}.vtt").write_text("WEBVTT\n\n" + cues, encoding="utf-8")
        (sd / f"{key}_hls.vtt").write_text(
            f"WEBVTT\nX-TIMESTAMP-MAP=MPEGTS:{mpegts},LOCAL:00:00:00.000\n\n" + cues, encoding="utf-8")
        td = max(1, math.ceil(duration))
        (sd / f"{key}.m3u8").write_text(
            "#EXTM3U\n#EXT-X-VERSION:3\n"
            f"#EXT-X-TARGETDURATION:{td}\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n"
            f"#EXTINF:{duration:.3f},\n{key}_hls.vtt\n#EXT-X-ENDLIST\n", encoding="utf-8")
        result.append({"lang": lang, "label": label, "file": f"subs/{key}.vtt", "playlist": f"subs/{key}.m3u8"})
    return result


def extract_embedded_subs(src: Path, probe, tmpdir: Path):
    """Текстовые субтитры из контейнера (mkv/mp4) -> [(lang, cues, label)]"""
    out = []
    idx = 0
    for st in probe.get("streams", []):
        if st.get("codec_type") != "subtitle":
            continue
        codec = st.get("codec_name", "")
        n = idx
        idx += 1
        if codec not in ("subrip", "ass", "ssa", "mov_text", "webvtt", "text"):
            continue
        lang3 = (st.get("tags", {}) or {}).get("language", "und").lower()
        lang = LANG3.get(lang3, lang3[:2] if lang3 != "und" else "und")
        dst = tmpdir / f"_emb_{n}.vtt"
        try:
            run(["ffmpeg", "-v", "error", "-y", "-i", str(src), "-map", f"0:s:{n}", "-f", "webvtt", str(dst)])
            out.append((lang, to_vtt_cues(read_text(dst)), LANG_LABELS.get(lang, lang)))
        except PrepError as e:
            log(f"! встроенные субтитры #{n} не извлечены: {e}", indent=2)
        finally:
            dst.unlink(missing_ok=True)
    return out


def translate_cues(cues: str, src_lang: str, dst_lang: str) -> str:
    """Автоперевод субтитров офлайн через Argos Translate (pip install argostranslate)."""
    try:
        import argostranslate.translate as at  # type: ignore
    except ImportError:
        raise PrepError("для --translate нужен пакет argostranslate и модель en->ru (см. README)")
    blocks = cues.strip().split("\n\n")
    out = []
    for b in blocks:
        lines = b.split("\n")
        text = " ".join(lines[1:]).strip()
        tr = at.translate(text, src_lang, dst_lang) if text else ""
        out.append(lines[0] + "\n" + tr)
    return "\n\n".join(out) + "\n"


# ---------------------------------------------------------------- кодирование

class Partial(Exception):
    """Время (--time-budget) вышло: прогресс сохранён, повторный запуск продолжит."""


DEADLINE = None  # time.time(), после которого не начинаем новый кусок
WORKED = [False]  # в этом запуске уже закодирован хотя бы один кусок


def build_cmd(src: Path, astreams, audio_track, deinterlace, preset, ss=None, t=None, start_number=0, out_name="index.m3u8"):
    pre = "scale='trunc(iw*sar/2)*2':ih,setsar=1"
    if deinterlace:
        pre = "bwdif=mode=send_frame:deint=interlaced," + pre
    fc = f"[0:v:0]{pre},split={len(PROFILES)}" + "".join(f"[s{i}]" for i in range(len(PROFILES))) + ";"
    fc += ";".join(
        f"[s{i}]scale=w='min({p['w']},iw)':h='min({p['h']},ih)':force_original_aspect_ratio=decrease:force_divisible_by=2[v{p['name']}]"
        for i, p in enumerate(PROFILES))

    cmd = ["ffmpeg", "-hide_banner", "-nostats", "-y"]
    if ss is not None:
        cmd += ["-ss", f"{ss:.3f}"]
    if t is not None:
        cmd += ["-t", f"{t:.3f}"]
    cmd += ["-i", str(src)]
    if astreams:
        at = min(max(audio_track, 0), len(astreams) - 1)
        amap = f"0:a:{at}"
    else:
        cmd += ["-f", "lavfi", "-i", "anullsrc=r=48000:cl=stereo"]
        amap = "1:a:0"
    cmd += ["-filter_complex", fc]
    for p in PROFILES:
        cmd += ["-map", f"[v{p['name']}]", "-map", amap]
    if not astreams:
        cmd += ["-shortest"]
    if ss:
        # непрерывные метки времени между кусками
        cmd += ["-output_ts_offset", f"{ss:.3f}"]
    cmd += ["-c:v", "libx264", "-preset", preset, "-profile:v", "main", "-pix_fmt", "yuv420p",
            "-force_key_frames", f"expr:gte(t,n_forced*{SEG})", "-sc_threshold", "0", "-flags", "+cgop"]
    for i, p in enumerate(PROFILES):
        cmd += [f"-b:v:{i}", f"{p['b']}k", f"-maxrate:v:{i}", f"{p['max']}k", f"-bufsize:v:{i}", f"{p['buf']}k"]
    cmd += ["-c:a", "aac", "-b:a", f"{AUDIO_KBPS}k", "-ac", "2", "-ar", "48000",
            "-max_muxing_queue_size", "4096",
            "-f", "hls", "-hls_time", str(SEG), "-hls_playlist_type", "vod",
            "-hls_flags", "independent_segments", "-hls_segment_type", "mpegts",
            "-start_number", str(start_number),
            "-hls_segment_filename", "v%v/seg_%05d.ts",
            "-var_stream_map", " ".join(f"v:{i},a:{i},name:{p['name']}" for i, p in enumerate(PROFILES)),
            "-progress", "pipe:1",
            "v%v/" + out_name]
    return cmd


def run_ffmpeg(cmd, cwd, offset, total, label):
    import threading
    t0 = time.time()
    proc = subprocess.Popen(cmd, cwd=cwd, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
    last = 0.0
    err_tail = []

    def drain():
        for line in proc.stderr:
            err_tail.append(line)
            if len(err_tail) > 60:
                del err_tail[:20]
    th = threading.Thread(target=drain, daemon=True)
    th.start()
    for line in proc.stdout:
        if line.startswith("out_time_us=") or line.startswith("out_time_ms="):
            try:
                t = int(line.split("=")[1]) / 1e6
            except ValueError:
                continue
            if total > 0 and time.time() - last > 5:
                last = time.time()
                pct = min(100, (offset + t) * 100 / total)
                speed = t / max(0.1, time.time() - t0)
                log(f"{label}: {pct:5.1f}%  ({fmt_dur(offset + t)} / {fmt_dur(total)}, x{speed:.1f})", indent=2)
    proc.wait()
    th.join(timeout=2)
    if proc.returncode != 0:
        raise PrepError("ffmpeg: " + "".join(err_tail[-25:]))
    return time.time() - t0


def encode(src: Path, outdir: Path, args, label: str):
    src = src.resolve()  # ffmpeg запускается с cwd=outdir
    probe = ffprobe(src)
    vstreams = [s for s in probe["streams"] if s.get("codec_type") == "video" and s.get("disposition", {}).get("attached_pic", 0) == 0]
    astreams = [s for s in probe["streams"] if s.get("codec_type") == "audio"]
    if not vstreams:
        raise PrepError(f"в {src.name} нет видеодорожки")
    src_dur = float(probe.get("format", {}).get("duration") or 0)
    state_p = outdir / ".encode-state.json"
    state = json.loads(state_p.read_text()) if state_p.exists() else {}
    if state.get("done"):
        log(f"уже закодировано ранее: {src.name}", indent=2)
        return probe, src_dur
    v = vstreams[0]
    log(f"исходник: {src.name}  {v.get('width')}x{v.get('height')} {v.get('codec_name')}, "
        f"аудио: {len(astreams)}, длительность {fmt_dur(src_dur)}", indent=2)
    if not astreams:
        log("! в исходнике нет звука — добавляю тишину", indent=2)
    for p in PROFILES:
        (outdir / f"v{p['name']}").mkdir(parents=True, exist_ok=True)

    chunk = int(args.chunk // SEG * SEG) if args.chunk else 0
    if not chunk or src_dur <= chunk:
        if DEADLINE and WORKED[0] and time.time() > DEADLINE:
            raise Partial(label)
        WORKED[0] = True
        took = run_ffmpeg(build_cmd(src, astreams, args.audio_track, args.deinterlace, args.preset), outdir, 0, src_dur, label)
        log(f"кодирование заняло {fmt_dur(took)}", indent=2)
    else:
        # Кусками по chunk секунд (кратно SEG): можно прерывать и продолжать
        n = math.ceil(src_dur / chunk)
        done = state.get("chunks", 0)
        if state.get("chunk") not in (None, chunk):
            raise PrepError(f"размер куска изменился ({state.get('chunk')} -> {chunk}); удалите {outdir}")
        last_took = state.get("last_took", 0)
        while done < n:
            if DEADLINE and WORKED[0] and (time.time() + last_took * 1.2 > DEADLINE):
                state.update(chunk=chunk, chunks=done, last_took=last_took)
                state_p.write_text(json.dumps(state))
                raise Partial(f"{label}: {done}/{n} кусков")
            ss = done * chunk
            t = min(chunk, src_dur - ss)
            cmd = build_cmd(src, astreams, args.audio_track, args.deinterlace, args.preset,
                            ss=ss, t=t, start_number=done * (chunk // SEG), out_name=f"part{done:03d}.m3u8")
            last_took = run_ffmpeg(cmd, outdir, ss, src_dur, label)
            WORKED[0] = True
            done += 1
            state.update(chunk=chunk, chunks=done, last_took=last_took)
            state_p.write_text(json.dumps(state))
            log(f"кусок {done}/{n} за {fmt_dur(last_took)}", indent=2)
        # склейка плейлистов кусков
        for p in PROFILES:
            vd = outdir / f"v{p['name']}"
            lines, maxd = [], 0.0
            for i in range(n):
                part = vd / f"part{i:03d}.m3u8"
                for ln in part.read_text().splitlines():
                    if ln.startswith("#EXTINF:"):
                        maxd = max(maxd, float(ln[8:].split(",")[0]))
                        lines.append(ln)
                    elif ln and not ln.startswith("#"):
                        lines.append(ln)
            head = ["#EXTM3U", "#EXT-X-VERSION:6", f"#EXT-X-TARGETDURATION:{math.ceil(maxd)}",
                    "#EXT-X-MEDIA-SEQUENCE:0", "#EXT-X-PLAYLIST-TYPE:VOD", "#EXT-X-INDEPENDENT-SEGMENTS"]
            (vd / "index.m3u8").write_text("\n".join(head + lines + ["#EXT-X-ENDLIST"]) + "\n")
            for i in range(n):
                (vd / f"part{i:03d}.m3u8").unlink(missing_ok=True)
    state["done"] = True
    state_p.write_text(json.dumps(state))
    return probe, src_dur


def parse_playlist(p: Path):
    total, segs = 0.0, []
    for line in p.read_text().splitlines():
        if line.startswith("#EXTINF:"):
            total += float(line[8:].split(",")[0])
        elif line and not line.startswith("#"):
            segs.append(line.strip())
    return total, segs


def verify_and_master(outdir: Path, src_dur: float, subs_meta, quiet=False):
    """Автопроверка: длительности профилей совпадают, сегменты не пустые. Пишет master.m3u8."""
    info = []
    for p in PROFILES:
        pl = outdir / f"v{p['name']}" / "index.m3u8"
        if not pl.exists():
            raise PrepError(f"нет {pl}")
        dur, segs = parse_playlist(pl)
        if not segs:
            raise PrepError(f"{pl}: нет сегментов")
        peak, total_bytes = 0, 0
        lines = pl.read_text().splitlines()
        seg_durs = [float(l[8:].split(",")[0]) for l in lines if l.startswith("#EXTINF:")]
        for s, d in zip(segs, seg_durs):
            f = pl.parent / s
            if not f.exists() or f.stat().st_size == 0:
                raise PrepError(f"пустой или отсутствующий сегмент {f}")
            size = f.stat().st_size
            total_bytes += size
            if d > 0.5:
                peak = max(peak, size * 8 / d)
        if max(seg_durs) > SEG * 1.6:
            log(f"! {p['name']}p: самый длинный сегмент {max(seg_durs):.2f} с (ожидалось ~{SEG})", indent=2)
        first = ffprobe(pl.parent / segs[0])
        vs = next(s for s in first["streams"] if s["codec_type"] == "video")
        info.append({"p": p, "dur": dur, "segs": len(segs), "peak": int(peak), "avg": int(total_bytes * 8 / max(dur, 0.1)),
                     "w": vs["width"], "h": vs["height"], "level": int(vs.get("level", 31)),
                     "profile": vs.get("profile", "Main"),
                     "start": float(first["format"].get("start_time", 1.4))})

    d0 = info[0]["dur"]
    for x in info[1:]:
        if abs(x["dur"] - d0) > 0.5:
            raise PrepError(f"длительности профилей не совпадают: {d0:.2f} vs {x['dur']:.2f}")
    if src_dur > 0 and abs(d0 - src_dur) > max(3.0, src_dur * 0.02):
        raise PrepError(f"длительность HLS {d0:.1f} с сильно отличается от исходника {src_dur:.1f} с")

    lines = ["#EXTM3U", "#EXT-X-VERSION:3", "#EXT-X-INDEPENDENT-SEGMENTS"]
    sub_entries = []
    if subs_meta:
        for sub in subs_meta:
            lines.append(f'#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID="subs",NAME="{sub["label"]}",LANGUAGE="{sub["lang"]}",'
                         f'DEFAULT=NO,AUTOSELECT=YES,FORCED=NO,URI="{sub["playlist"]}"')
            sub_entries.append(sub)
    for x in info:
        prof = {"Constrained Baseline": "42e0", "Baseline": "4200", "Main": "4d40", "High": "6400"}.get(x["profile"], "4d40")
        codecs = f"avc1.{prof}{x['level']:02x},mp4a.40.2"
        attrs = (f"BANDWIDTH={max(x['peak'], x['avg'])},AVERAGE-BANDWIDTH={x['avg']},RESOLUTION={x['w']}x{x['h']},"
                 f'CODECS="{codecs}"')
        if sub_entries:
            attrs += ',SUBTITLES="subs"'
        lines.append("#EXT-X-STREAM-INF:" + attrs)
        lines.append(f"v{x['p']['name']}/index.m3u8")
    (outdir / "master.m3u8").write_text("\n".join(lines) + "\n")
    for x in ([] if quiet else info):
        log(f"✓ {x['p']['name']}p: {x['w']}x{x['h']}, {x['segs']} сегм., {fmt_dur(x['dur'])}, "
            f"ср. {x['avg'] // 1000} кбит/с, пик {x['peak'] // 1000} кбит/с", indent=2)
    return d0, info[0]["start"]


# ---------------------------------------------------------------- тайтл

def load_meta(slug: str, folder: Path, meta_dir: Path):
    for p in (folder / "meta.json", meta_dir / f"{slug}.json"):
        if p.exists():
            try:
                m = json.loads(p.read_text(encoding="utf-8"))
            except json.JSONDecodeError as e:
                raise PrepError(f"{p}: ошибка JSON: {e}")
            return m, p
    raise PrepError(f"нет meta.json: положите его в {folder}/ или {meta_dir}/{slug}.json")


def validate_meta(m):
    missing = [k for k in ("type", "title", "year", "description", "genre", "language", "source", "license") if not m.get(k)]
    if missing:
        raise PrepError("в meta.json не заполнены поля: " + ", ".join(missing))
    if m["type"] not in TYPES:
        raise PrepError(f"type должен быть одним из {sorted(TYPES)}")


def find_videos(folder: Path):
    return sorted([p for p in folder.iterdir() if p.is_file() and p.suffix.lower() in VIDEO_EXT and not p.name.startswith(".")])


EP_RE = re.compile(r"(?:^|[^a-z0-9])(?:s(\d{1,2}))?[ ._-]?e(?:p)?(\d{1,3})(?:[^0-9]|$)", re.I)


def episode_num(name: str):
    m = EP_RE.search(name.lower())
    if m:
        return int(m.group(1) or 1), int(m.group(2))
    return None


def collect_subs(folder: Path, prefix: str = None):
    """Внешние субтитры. Для серий — файлы, начинающиеся с имени серии (e01.ru.srt)."""
    subs = []
    for p in sorted(folder.iterdir()):
        if p.suffix.lower() not in SUB_EXT:
            continue
        if prefix is not None:
            n = episode_num(p.name)
            if not n or f"e{n[1]:02d}" != prefix:
                continue
        lang = detect_lang(p.name) or "und"
        subs.append((lang, to_vtt_cues(read_text(p)), LANG_LABELS.get(lang, lang)))
    return subs


def prepare_item(src: Path, outdir: Path, subs_ext, args, label, translate_to=None):
    outdir.mkdir(parents=True, exist_ok=True)
    probe, src_dur = encode(src, outdir, args, label)
    subs = list(subs_ext)
    if not args.no_embedded_subs:
        subs += extract_embedded_subs(src, probe, outdir)
    # dedupe by lang: внешние важнее встроенных
    seen, uniq = set(), []
    for s in subs:
        if s[0] in seen:
            continue
        seen.add(s[0])
        uniq.append(s)
    subs = uniq
    if translate_to and translate_to not in seen:
        base = next((s for s in subs if s[0] == "en"), None)
        if base:
            log(f"автоперевод субтитров en -> {translate_to} ...", indent=2)
            subs.append((translate_to, translate_cues(base[1], "en", translate_to),
                         LANG_LABELS.get(translate_to, translate_to) + " (автоперевод)"))
        else:
            log(f"! нет английских субтитров для автоперевода", indent=2)
    # Русские первыми
    subs.sort(key=lambda s: (s[0] != "ru", s[0]))
    # сначала проверяем видео, потом пишем субтитры (нужен MPEGTS старта)
    dur, start = verify_and_master(outdir, src_dur, False)
    mpegts = int(round(start * 90000))
    sub_meta = write_subtitles(subs, outdir, dur, mpegts)
    if sub_meta:
        verify_and_master(outdir, src_dur, sub_meta, quiet=True)  # переписать master c группой субтитров
        log("субтитры: " + ", ".join(s["label"] for s in sub_meta), indent=2)
    elif "ru" not in seen:
        log("! русских субтитров нет (по ТЗ нужны для фильмов стенда)", indent=2)
    return dur, sub_meta


# ---------------------------------------------------------------- приём inbox
# Что бы ни положили в inbox, перед подготовкой оно приводится к виду
# inbox/<slug>/ + meta.json: файл прямо в inbox, папка с обычным названием,
# папки-категории films/ cartoons/ series/, нет meta.json.

SLUG_RE = re.compile(r"^[a-z0-9][a-z0-9_-]{0,80}$")
CATEGORY_DIRS = {
    "film": "film", "films": "film", "movie": "film", "movies": "film", "фильм": "film", "фильмы": "film",
    "cartoon": "cartoon", "cartoons": "cartoon", "мультфильм": "cartoon", "мультфильмы": "cartoon", "мультики": "cartoon",
    "series": "series", "serials": "series", "сериал": "series", "сериалы": "series",
}
TRANSLIT = dict(zip(
    "абвгдеёжзийклмнопрстуфхцчшщъыьэюяўқғҳ",
    ["a", "b", "v", "g", "d", "e", "e", "zh", "z", "i", "y", "k", "l", "m", "n", "o", "p", "r", "s", "t", "u",
     "f", "kh", "ts", "ch", "sh", "shch", "", "y", "", "e", "yu", "ya", "o", "q", "g", "h"]))
QUALITY_RE = re.compile(r"\b(\d{3,4}p|[hx]\.?26[45]|hevc|web-?dl|web-?rip|bd-?rip|hd-?rip|dvd-?rip|blu-?ray|hdtv|ac3|aac|dts|"
                        r"proper|repack|extended|remux|rus|eng|dub|mvo|avo)\b", re.I)


def slugify(name: str) -> str:
    s = "".join(TRANSLIT.get(c, c) for c in name.lower())
    s = re.sub(r"[^a-z0-9]+", "-", s).strip("-")
    return s[:80].strip("-")


def human_title(name: str):
    """'Toy.Story.5.2026.1080p.WEB-DL' -> ('Toy Story 5', 2026)."""
    text = re.sub(r"[._]+", " ", name)
    years = re.findall(r"(?<!\d)(19[0-9]{2}|20[0-9]{2})(?!\d)", text)
    year = int(years[-1]) if years else None
    if year:
        text = text[:text.rfind(str(year))] or text.replace(str(year), " ")
    text = re.sub(r"[\[(].*?[\])]", " ", text)
    text = QUALITY_RE.sub(" ", text)
    text = re.sub(r"[\s\-–(\[]+$", "", re.sub(r"\s+", " ", text)).strip()
    return (text or name.strip()), year


EP_LOOSE_RE = re.compile(r"(?:серия|series|episode|ep)\s*\d+|^\d{1,3}$", re.I)


def natural_key(p: Path):
    return [int(t) if t.isdigit() else t.lower() for t in re.split(r"(\d+)", p.name)]


def free_slug(inbox: Path, slug: str, keep: Path = None) -> str:
    base, n = slug, 2
    while (inbox / slug).exists() and (inbox / slug) != keep:
        slug = f"{base}-{n}"
        n += 1
    return slug


def write_auto_meta(folder: Path, human: str, kind: str):
    title, year = human_title(human)
    videos = find_videos(folder)
    if not kind:
        numbered = [v for v in videos if episode_num(v.name) or EP_LOOSE_RE.search(v.stem)]
        kind = "series" if len(numbered) > 1 else "film"
    meta = {
        "type": kind, "title": title, "original_title": "", "year": year or int(time.strftime("%Y")),
        "description": "Описание не добавлено.", "genre": "не указан", "language": "не указан",
        "source": "локальный файл", "license": "не указана — только для локального просмотра",
        "auto": True,
    }
    (folder / "meta.json").write_text(json.dumps(meta, ensure_ascii=False, indent=2), encoding="utf-8")
    log(f"  meta.json создан автоматически ({kind}, «{title}», {meta['year']}) — поправьте {folder}/meta.json при желании")


def adopt(entry: Path, inbox: Path, meta_dir: Path, kind: str = None):
    """Один элемент inbox (файл или папка) -> inbox/<slug>/ с видео и meta.json."""
    human = entry.stem if entry.is_file() else entry.name
    title, year = human_title(human)
    slug = slugify(f"{title} {year or ''}") or slugify(human) or f"title-{int(time.time())}"
    if entry.is_file():
        if entry.suffix.lower() not in VIDEO_EXT:
            return
        slug = free_slug(inbox, slug)
        target = inbox / slug
        target.mkdir()
        for f in sorted(entry.parent.iterdir()):
            if f.is_file() and (f == entry or (f.suffix.lower() in SUB_EXT and f.name.startswith(entry.stem + "."))):
                shutil.move(str(f), str(target / f.name))
        log(f"приём: файл «{entry.name}» -> inbox/{slug}/")
    else:
        if not find_videos(entry):
            return
        target = entry
        if entry.parent != inbox or not SLUG_RE.match(entry.name):
            slug = free_slug(inbox, slug, keep=entry if entry.parent == inbox else None)
            target = inbox / slug
            if target != entry:
                shutil.move(str(entry), str(target))
                log(f"приём: папка «{entry.name}» -> inbox/{slug}/")
        slug = target.name
    if not (target / "meta.json").exists() and not (meta_dir / f"{slug}.json").exists():
        write_auto_meta(target, human, kind)
    elif kind and (target / "meta.json").exists():
        m = json.loads((target / "meta.json").read_text(encoding="utf-8"))
        if not m.get("type"):
            m["type"] = kind
            (target / "meta.json").write_text(json.dumps(m, ensure_ascii=False, indent=2), encoding="utf-8")


def intake(inbox: Path, meta_dir: Path):
    for entry in sorted(inbox.iterdir()):
        if entry.name.startswith((".", "_")):
            continue
        kind = CATEGORY_DIRS.get(entry.name.lower()) if entry.is_dir() else None
        if kind:
            for child in sorted(entry.iterdir()):
                if not child.name.startswith((".", "_")):
                    adopt(child, inbox, meta_dir, kind)
            continue
        try:
            adopt(entry, inbox, meta_dir)
        except OSError as e:
            log(f"✗ приём «{entry.name}»: {e}")


def process_title(folder: Path, args) -> bool:
    slug = folder.name
    if not SLUG_RE.match(slug):
        log(f"✗ {slug}: имя папки должно быть slug (латиница в нижнем регистре, цифры, -)")
        return False
    log(f"\n=== {slug} ===")
    meta, meta_path = load_meta(slug, folder, Path(args.meta))
    validate_meta(meta)
    media = Path(args.media)
    final = media / slug
    if final.exists() and not args.force:
        log(f"уже есть в media/{slug} — пропуск (перекодировать: --force)", indent=1)
        return True
    videos = find_videos(folder)
    if not videos:
        raise PrepError("в папке нет видеофайла")

    tmp = media / f".tmp-{slug}"
    resumable = tmp.exists() and any(tmp.rglob(".encode-state.json")) and not args.restart
    if tmp.exists() and not resumable:
        shutil.rmtree(tmp)
    if resumable:
        log("продолжаю прерванную подготовку", indent=1)
    tmp.mkdir(parents=True, exist_ok=True)
    translate_to = "ru" if args.translate else None
    out = {
        "id": slug, "type": meta["type"], "title": meta["title"], "original_title": meta.get("original_title", ""),
        "year": int(meta["year"]), "description": meta["description"], "genre": meta["genre"],
        "language": meta["language"], "source": meta["source"], "license": meta["license"],
        "prepared_at": time.strftime("%Y-%m-%dT%H:%M:%S"),
    }
    try:
        if meta["type"] == "series":
            eps_meta = {int(e["num"]): e for e in meta.get("episodes", [])}
            files = {}
            for v in videos:
                n = episode_num(v.name)
                if n:
                    files[n[1]] = (n[0], v)
            if not files:
                files = {i + 1: (1, v) for i, v in enumerate(sorted(videos, key=natural_key))}
                log("! в именах файлов нет номеров серий (e01, S01E01) — нумерую по порядку имён: "
                    + ", ".join(f"{n}={v.name}" for n, (_, v) in files.items()), indent=1)
            episodes = []
            total = 0.0
            for num in sorted(files):
                season, src = files[num]
                em = eps_meta.get(num, {})
                d = f"e{num:02d}"
                log(f"-- серия {num}: {em.get('title', '')}", indent=1)
                dur, subs = prepare_item(src, tmp / d, collect_subs(folder, d), args, f"e{num:02d}", translate_to)
                for s in subs:
                    s["file"] = f"{d}/{s['file']}"
                    s["playlist"] = f"{d}/{s['playlist']}"
                episodes.append({"season": int(em.get("season", season)), "num": num,
                                 "title": em.get("title", f"Серия {num}"), "dir": d,
                                 "duration": round(dur, 3), "hls": f"{d}/master.m3u8", "subtitles": subs})
                total += dur
            missing = sorted(set(eps_meta) - set(files))
            if missing:
                log(f"! в meta.json есть серии без файлов: {missing}", indent=1)
            out["episodes"] = episodes
            out["duration"] = round(total, 3)
            out["subtitles"] = []
        else:
            if len(videos) > 1:
                videos.sort(key=lambda p: p.stat().st_size, reverse=True)
                log(f"! несколько видеофайлов, беру самый большой: {videos[0].name}", indent=1)
            dur, subs = prepare_item(videos[0], tmp, collect_subs(folder), args, slug, translate_to)
            out["hls"] = "master.m3u8"
            out["duration"] = round(dur, 3)
            out["subtitles"] = subs
        (tmp / "meta.json").write_text(json.dumps(out, ensure_ascii=False, indent=2), encoding="utf-8")
    except Partial:
        raise
    except Exception:
        if not args.keep_tmp:
            shutil.rmtree(tmp, ignore_errors=True)
        raise

    for f in tmp.rglob(".encode-state.json"):
        f.unlink()
    # Атомарная подмена: каталог никогда не видит недописанную папку
    if final.exists():
        old = media / f".old-{slug}-{int(time.time())}"
        final.rename(old)
        tmp.rename(final)
        shutil.rmtree(old, ignore_errors=True)
    else:
        tmp.rename(final)
    size = sum(f.stat().st_size for f in final.rglob("*") if f.is_file())
    log(f"✓ готово: media/{slug}  ({size / 1e9:.2f} ГБ, {fmt_dur(out['duration'])})", indent=1)

    if not args.keep_inbox:
        done = folder.parent / "_done"
        done.mkdir(exist_ok=True)
        dst = done / slug
        if dst.exists():
            dst = done / f"{slug}-{int(time.time())}"
        folder.rename(dst)
        log(f"исходники перенесены в inbox/_done/{dst.name}", indent=1)
    return True


def check_media(media: Path):
    """Проверка уже подготовленного контента (без перекодирования)."""
    ok = True
    for d in sorted(p for p in media.iterdir() if p.is_dir() and not p.name.startswith((".", "_"))):
        try:
            m = json.loads((d / "meta.json").read_text(encoding="utf-8"))
            items = [d] if not m.get("episodes") else [d / e["dir"] for e in m["episodes"]]
            for it in items:
                durs = []
                for p in PROFILES:
                    dur, segs = parse_playlist(it / f"v{p['name']}" / "index.m3u8")
                    for s in segs:
                        f = it / f"v{p['name']}" / s
                        if not f.exists() or f.stat().st_size == 0:
                            raise PrepError(f"пустой сегмент {f}")
                    durs.append(dur)
                if max(durs) - min(durs) > 0.5:
                    raise PrepError(f"{it.name}: длительности профилей {durs}")
            log(f"✓ {d.name}: {m['title']} ({len(items)} шт.)")
        except Exception as e:
            ok = False
            log(f"✗ {d.name}: {e}")
    return ok


def main():
    ap = argparse.ArgumentParser(description="inbox -> HLS для Wi-Fi портала")
    ap.add_argument("--inbox", default="content/inbox")
    ap.add_argument("--media", default="content/media")
    ap.add_argument("--meta", default="content/meta", help="папка с <slug>.json (если meta.json нет в inbox)")
    ap.add_argument("--only", action="append", help="обработать только этот slug (можно несколько)")
    ap.add_argument("--force", action="store_true", help="перекодировать, даже если уже есть в media")
    ap.add_argument("--preset", default=os.environ.get("X264_PRESET", "medium"), help="x264 preset (veryfast для черновиков)")
    ap.add_argument("--audio-track", type=int, default=0, help="номер аудиодорожки исходника")
    ap.add_argument("--deinterlace", action="store_true")
    ap.add_argument("--translate", action="store_true", help="автоперевод en->ru субтитров (argostranslate)")
    ap.add_argument("--no-embedded-subs", action="store_true")
    ap.add_argument("--keep-inbox", action="store_true", help="не переносить исходники в inbox/_done")
    ap.add_argument("--keep-tmp", action="store_true", help="не удалять временную папку при ошибке")
    ap.add_argument("--check", action="store_true", help="только проверить содержимое media")
    ap.add_argument("--chunk", type=int, default=0, help="кодировать кусками по N секунд (можно прерывать и продолжать)")
    ap.add_argument("--time-budget", type=int, default=0, help="не начинать новый кусок после N секунд работы (выход с кодом 75)")
    ap.add_argument("--restart", action="store_true", help="не продолжать прерванную подготовку, начать заново")
    args = ap.parse_args()

    if shutil.which("ffmpeg") is None or shutil.which("ffprobe") is None:
        sys.exit("нужны ffmpeg и ffprobe (или запускайте через: docker compose run --rm prepare)")
    media = Path(args.media)
    media.mkdir(parents=True, exist_ok=True)
    if args.check:
        sys.exit(0 if check_media(media) else 1)

    inbox = Path(args.inbox)
    if not args.only:
        intake(inbox, Path(args.meta))
    folders = sorted(p for p in inbox.iterdir()
                     if p.is_dir() and not p.name.startswith((".", "_")) and p.name.lower() not in CATEGORY_DIRS)
    if args.only:
        folders = [p for p in folders if p.name in set(args.only)]
    waiting = [p.name for p in folders if not find_videos(p)]
    folders = [p for p in folders if find_videos(p)]
    if waiting:
        log(f"ждут видеофайлов (пропущены): {', '.join(waiting)}")
    if not folders:
        log(f"inbox пуст ({inbox}) — нечего делать")
        return
    t0 = time.time()
    global DEADLINE
    if args.time_budget:
        DEADLINE = t0 + args.time_budget
    ok, failed = 0, []
    for f in folders:
        try:
            if process_title(f, args):
                ok += 1
        except Partial as e:
            log(f"⏸ время вышло ({e}) — запустите ту же команду ещё раз, продолжу с места остановки")
            sys.exit(75)
        except PrepError as e:
            failed.append(f.name)
            log(f"✗ {f.name}: {e}", indent=1)
        except KeyboardInterrupt:
            log("прервано")
            sys.exit(130)
    log(f"\nИтог: готово {ok}, ошибок {len(failed)} {failed if failed else ''}, время {fmt_dur(time.time() - t0)}")
    log("Каталог обновится сам в течение CATALOG_SCAN_INTERVAL (по умолчанию 30 с).")
    sys.exit(1 if failed else 0)


if __name__ == "__main__":
    main()
