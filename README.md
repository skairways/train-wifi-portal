# Кино в поезде — Wi-Fi портал (домашний стенд)

Пилотный стенд по ТЗ «Домашний стенд пилотной версии Wi-Fi портала для поездов»:
Captive Portal, раздача HLS, каталог с плеером и сохранением прогресса, статистика,
админ-панель с мониторингом, скрипт подготовки контента, тесты. Всё работает **без интернета**.

```
 телефон ──Wi-Fi──► точка доступа (AP/bridge, без DHCP) ──кабель──► сервер 10.10.0.1
                                                                    ├─ dnsmasq  DHCP + wildcard DNS (host network)
                                                                    ├─ nginx    портал, HLS, прокси captive → api
                                                                    └─ api      Go + SQLite (WAL)
```

## Состав репозитория

| Путь | Что |
|---|---|
| `docker-compose.yml` | боевой стенд (Ubuntu): `dnsmasq`, `api`, `nginx` в host-сети, `restart: unless-stopped` |
| `docker-compose.dev.yml` | разработка на Mac/Windows: без dnsmasq, портал на http://localhost:8080 |
| `.env.example` | все настройки (сеть, DHCP, админка, интервалы) |
| `dnsmasq/` | DHCP 10.10.0.10–10.10.1.250 (аренда 1 ч), DNS отвечает 10.10.0.1 на любое имя, опция 114 |
| `nginx/` | `worker_connections 4096`, `sendfile`, `open_file_cache`, кеш `.m3u8` 10 с, `.ts` — год |
| `api/` | бэкенд на Go: captive, каталог, устройства, прогресс, события, рейсы, статистика, админка, CSV, мониторинг |
| `web/portal/` | фронтенд на чистом JS: главная, карточка, плеер (hls.js / нативный HLS на iOS), `/welcome` |
| `scripts/prepare.py` | inbox → HLS 720p + 480p, субтитры WebVTT, meta.json, автопроверка |
| `content/meta/` | готовые описания 15 тайтлов стенда (+ запасной сериал) |
| `tests/k6/hls-load.js` | нагрузочный тест: 100 клиентов × 30 мин |
| `deploy/` | настройка Ubuntu: статический IP, запрет маршрутизации, Docker |
| `docs/` | протокол испытаний, список контента и лицензий |

## 1. Разработка на Mac (Docker Desktop)

На macOS Docker работает внутри виртуальной машины, поэтому DHCP/DNS на реальный Ethernet с Mac не раздать.
Mac используется для разработки и проверки портала, плеера, админки и подготовки контента;
сам стенд поднимается на Ubuntu (раздел 2).

```bash
cd ~/Desktop/train-wifi-portal
make env                      # создаст .env из .env.example
make hashpw-dev               # введите пароль -> скопируйте хеш в ADMIN_PASSWORD_HASH в .env
make dev                      # http://localhost:8080 , админка http://localhost:8080/<ADMIN_PATH>/
make dev-prepare ARGS='--preset veryfast'   # подготовка контента из content/inbox
```

**MVP-тест с телефонов:** телефоны в той же Wi-Fi сети, что и Mac, открывают `http://<IP Mac>:8080`
(`make dev` печатает адрес; macOS может спросить разрешение на входящие подключения — разрешить).
Работает всё, кроме автооткрытия портала (нужен свой DHCP/DNS — только на Ubuntu-стенде).
Ограничение Docker Desktop: api видит всех клиентов с одного внутреннего IP, поэтому подтверждение портала
общее для всех телефонов, а метрика «IP с >1 UUID» в этом режиме не показательна.

Проверка captive-логики без сети стенда — заголовком `Host`:

```bash
curl -i -H 'Host: captive.apple.com' http://localhost:8080/hotspot-detect.html   # 302 -> /welcome
# нажать «Продолжить» на http://localhost:8080/welcome, затем:
curl -i -H 'Host: connectivitycheck.gstatic.com' http://localhost:8080/generate_204  # 204
```

Без Docker: `cd api && STATIC_DIR=../web/portal MEDIA_DIR=../content/media DB_PATH=../data/portal.db PORTAL_BASE_URL=http://localhost:8081 LISTEN_ADDR=127.0.0.1:8081 go run .` — api сам отдаст фронтенд и `/media` и повторит маршрутизацию nginx.

## 2. Установка стенда с нуля (Ubuntu Server 24.04)

**Железо:** x86-64, 4+ ядра, 8–16 ГБ RAM, SSD 100+ ГБ, Ethernet 1 Гбит/с.
**Точка доступа:** режим AP/bridge, **DHCP выключен**, адрес 10.10.0.2/23, шлюз/DNS 10.10.0.1.
Открытая сеть с одним SSID, изоляция клиентов включена, 5 ГГц, канал 40 МГц, минимальная скорость 12 Мбит/с.
Точка соединяется кабелем **только** с сервером: домашний роутер с DHCP в этой сети ломает тест.

```bash
git clone <repo> /opt/train-wifi-portal && cd /opt/train-wifi-portal   # или скопировать папку
ip -br link                                   # узнать имя LAN-интерфейса (например enp2s0)
sudo ./deploy/setup-ubuntu.sh enp2s0          # Docker, статический 10.10.0.1/23, запрет форвардинга
nano .env                                     # ADMIN_PATH — секретный путь админки
make hashpw                                   # хеш пароля -> ADMIN_PASSWORD_HASH в .env
make up                                       # сборка образов (нужен интернет только сейчас)
make smoke BASE=http://10.10.0.1              # быстрая проверка
```

После этого интернет-интерфейс можно отключить. Docker включён в автозагрузку, у всех контейнеров
`restart: unless-stopped`: после внезапного отключения питания стенд поднимается сам.
SQLite работает в режиме WAL с `synchronous=FULL` и проверкой целостности при старте.

### Как работает Captive Portal

1. DHCP выдаёт адрес, шлюз и DNS = 10.10.0.1. DNS отвечает 10.10.0.1 на **любое** имя.
2. Проверки ОС (`captive.apple.com`, `connectivitycheck.gstatic.com`, `www.msftconnecttest.com`, `detectportal.firefox.com` …)
   попадают в nginx → `api /captive/…`.
3. IP ещё не подтвердил портал → **302 на http://10.10.0.1/welcome** → ОС открывает мини-браузер.
4. «Продолжить» → `POST /api/portal/accept`: IP помечается на 2 часа (`PORTAL_PASS_TTL`), запись переживает перезапуск
   и привязана к MAC из аренды DHCP (если IP достанется другому устройству — пропуск недействителен).
5. Дальше проверки получают ожидаемые ответы: **204** (Android/Chrome OS), **Success**-HTML (Apple),
   `Microsoft Connect Test` / `Microsoft NCSI` (Windows), `success` (Firefox), `NetworkManager is online` (Linux).
   Для Windows `dns.msftncsi.com` резолвится в эталонный 131.107.255.255.
6. Опция DHCP 114 (RFC 8910) отдаёт `http://10.10.0.1/api/capport` (RFC 8908). iOS/Android могут игнорировать
   её без HTTPS — это нужно зафиксировать в протоколе.

В мини-браузере iOS/Android портал показывает подсказку «Откройте Safari/Chrome → portal.lan».

## 3. Контент

Каждый тайтл — папка `content/inbox/<slug>/`:

```
content/inbox/sintel/Sintel.2010.1080p.mkv      фильм/мультфильм: один видеофайл
content/inbox/sintel/ru.srt                     субтитры (имя = язык; .srt или .vtt)
content/inbox/pioneer-one/e01.mp4 e02.mp4 ...   сериал: e01, e02 … или S01E01
content/inbox/pioneer-one/e01.ru.srt            субтитры серии
```

**Можно класть как угодно — `prepare` сам приведёт к этому виду** перед подготовкой:

```
content/inbox/Toy.Story.5.2026.1080p.mkv        файл прямо в inbox      -> inbox/toy-story-5-2026/
content/inbox/История игрушек 5 (2026)/…        папка с обычным именем  -> inbox/istoriya-igrushek-5-2026/
content/inbox/films/…  cartoons/…  series/…     папки-категории (и фильмы/ мультфильмы/ сериалы/) задают тип
content/inbox/My Show/Серия 1.mp4 Серия 2.mp4   серии без e01/S01E01 нумеруются по порядку имён
```

Если `meta.json` нет — он создаётся автоматически (название и год из имени, тип — из категории или по числу серий,
остальные поля — заглушки); поправьте его и перезапустите с `--force`. Адрес тайтла — `/media/<slug>/master.m3u8`,
портал открывает его сам: с Mac `http://localhost:8080`, с телефона в той же Wi-Fi `http://<IP Mac>:8080`.

`meta.json` кладётся в папку тайтла **или** берётся из `content/meta/<slug>.json` (для 15 тайтлов стенда уже готовы).
Обязательные поля: `type` (film / series / cartoon), `title`, `year`, `description`, `genre`, `language`, `source`, `license`;
для сериала — `episodes: [{num, title}]`. Пример — любой файл в `content/meta/`.

**Добавить новый фильм — одна команда:**

```bash
make prepare                    # сервер; все папки из inbox
make prepare ARGS='--only sintel'
make dev-prepare ARGS='--preset veryfast'   # Mac, черновое качество быстрее
```

Скрипт: два профиля H.264 Main (720p 2,2/2,5 Мбит/с и 480p 0,9/1,0 Мбит/с) + AAC 128 кбит/с стерео за **один проход** ffmpeg,
сегменты 4 с с ключевым кадром в начале каждого, `master.m3u8` с обоими профилями и группой субтитров,
WebVTT (`subs/ru.vtt` для hls.js и `subs/ru.m3u8` с `X-TIMESTAMP-MAP` для нативного HLS iOS),
встроенные текстовые субтитры из mkv/mp4 извлекаются сами. **Автопроверка:** длительности профилей совпадают
(±0,5 с), совпадают с исходником, сегменты не пустые. Результат пишется во временную папку и подменяется атомарно;
исходники уезжают в `inbox/_done/`. Каталог в api пересканируется каждые 30 с — **без перезапуска**.

Проверить уже подготовленное: `make check-media`.

**Русские субтитры (автоперевод).** Если есть английские субтитры, `--translate` переводит их офлайн через
[Argos Translate](https://github.com/argosopentech/argos-translate) (установить `argostranslate` и модель en→ru,
пока есть интернет). Метка дорожки — «Русский (автоперевод)»; выборочно проверить вручную. Если субтитров нет вовсе
(у старых фильмов), их нужно найти отдельно (например, OpenSubtitles) и положить `ru.srt` рядом с видео.

Полный каталог (100 фильмов, 10 сериалов, 10 мультфильмов) загружается тем же скриптом.

## 4. Админ-панель

`http://10.10.0.1/<ADMIN_PATH>/` — секретный путь + пароль (PBKDF2-SHA256, 600 000 итераций).
5 неудачных попыток с одного IP за 15 мин → блокировка; при массовом переборе блокируется вход целиком.

- **Рейс:** «Начать рейс» / «Завершить рейс». Просмотры и события привязываются к текущему рейсу.
- **Статистика** за рейс или всё время: уникальные устройства, просмотры по каждому тайтлу, минуты просмотра,
  доля досмотревших (≥ 90 % или < 1 мин до конца), нажатия «Продолжить», активные клиенты (по аренде DHCP),
  «смотрят сейчас», **остановки воспроизведения > 2 с**, ошибки плеера, **IP с несколькими UUID**
  (замер известного ограничения «мини-браузер vs Safari»).
- **CSV для Excel** (UTF-8 BOM, разделитель «;», десятичная запятая): по фильмам, сырые просмотры, события.
- **Скрытие/показ** тайтлов, пересканирование media.
- **Мониторинг** (обновление 5 с): температура CPU, нагрузка, свободное место на SSD, RAM, число клиентов, аптайм.

## 5. Резервное копирование базы

```bash
make backup                                   # data/backups/portal-YYYYmmdd-HHMMSS.db (VACUUM INTO, на ходу)
# восстановление:
make down && cp data/backups/portal-XXXX.db data/portal.db && rm -f data/portal.db-wal data/portal.db-shm && make up
```

База — один файл `data/portal.db`; контент — `content/media/` (восстанавливается повторным `make prepare`).

## 6. Тесты и приёмка

```bash
make test                                    # unit/интеграционные тесты Go (captive, каталог, прогресс, админка,
                                             # сценарий статистики на 3 устройствах, CSV)
make smoke BASE=http://10.10.0.1             # портал, API, каталог, HLS, captive-ответы
make load-test BASE=http://10.10.0.1         # k6: 100 клиентов × 30 мин, критерий: 0 % ошибок, p95 сегмента < 1 с
```

Нагрузочный тест запускать с **другой машины по кабелю** (второй ноутбук в свитч/порт точки),
иначе меряется loopback. Параметры: `VUS`, `DURATION`, `VARIANT=v720|v480`.

Протокол испытаний — `docs/test-protocol.md` (шаблон по всем 7 тестам ТЗ).
Проверка «офлайн»: отключить интернет-интерфейс, `sudo tcpdump -ni enp2s0 not net 10.10.0.0/23` во время работы —
пусто; в DevTools на вкладке Network — только запросы к 10.10.0.1 / portal.lan (шрифты системные, hls.js локальный).

## 7. Известные риски

- **Android «Подключено без доступа к интернету».** После «Продолжить» Android получает 204 по HTTP,
  но его HTTPS-проверка (`https://www.google.com/generate_204`) без интернета не проходит. На части прошивок
  это даёт статус «ограниченное подключение» и/или переключение на мобильные данные. Подменить HTTPS-ответ Google
  нельзя. HTTPS на 10.10.0.1 отклоняется сразу (TCP RST), чтобы проверка не висела. Поведение по моделям —
  в протокол.
- **iOS мини-браузер (CNA)** имеет отдельное хранилище: в CNA и в Safari будет два UUID для одного телефона.
  Метрика «IP с >1 UUID» в админке показывает масштаб.
- **Конфликт DHCP** с домашним роутером: точка доступа должна быть подключена только к серверу.
- **Размер фронтенда:** собственный код ≈ 32 КБ (≈ 12 КБ gzip); hls.js light — 389 КБ (120 КБ gzip),
  загружается только на странице плеера и не грузится на iOS (там нативный HLS).

## 8. API (кратко)

| Метод | Путь | Назначение |
|---|---|---|
| GET | `/api/catalog` | разделы «Фильмы», «Сериалы», «Мультфильмы» |
| GET | `/api/titles/{id}` | карточка, эпизоды, HLS, субтитры |
| POST | `/api/devices` | регистрация устройства (UUID из localStorage + User-Agent) |
| GET/POST | `/api/progress` | «Продолжить просмотр» / сохранение позиции (каждые 15 с) |
| POST | `/api/events` | события плеера (play, stall, error, quality, subtitles …) |
| POST | `/api/portal/accept` | подтверждение портала |
| GET | `/api/portal/status`, `/api/capport` | статус / RFC 8908 |
| * | `/captive/*` | все запросы к «чужим» хостам (из nginx) |
| * | `/<ADMIN_PATH>/api/*` | админка: login, stats, monitor, trips, titles, rescan, export.csv |

Таблицы SQLite: `devices`, `titles`, `episodes`, `views`, `events`, `trips` (+ служебная `portal_passes`).
