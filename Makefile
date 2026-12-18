# Короткие команды. На сервере (Ubuntu) используется docker-compose.yml,
# на Mac/Windows для разработки — docker-compose.dev.yml (make dev ...).

COMPOSE      ?= docker compose
# IP Mac в домашней сети — чтобы телефоны открывали портал по http://<IP>:8080
DEV_LAN_IP   ?= $(shell ipconfig getifaddr en0 2>/dev/null || ipconfig getifaddr en1 2>/dev/null || hostname -I 2>/dev/null | cut -d' ' -f1)
export DEV_LAN_IP
DEV          := $(COMPOSE) -f docker-compose.dev.yml
ARGS         ?=

.PHONY: help env dev dev-down dev-logs dev-prepare hashpw-dev up down restart logs ps prepare check-media \
        hashpw backup test load-test smoke

help:
	@echo "Разработка (Mac):   make env, make hashpw-dev, make dev, make dev-prepare ARGS='--preset veryfast'"
	@echo "Сервер (Ubuntu):    make env, make hashpw, make up, make prepare, make logs"
	@echo "Проверки:           make test, make smoke, make load-test BASE=http://10.10.0.1"
	@echo "Обслуживание:       make backup, make check-media"

env:
	@test -f .env || (cp .env.example .env && echo "Создан .env — проверьте LAN_IF, ADMIN_PATH и задайте ADMIN_PASSWORD_HASH")
	@mkdir -p data/dnsmasq content/inbox content/media

# ---------- разработка ----------
dev: env
	$(DEV) up -d --build
	@echo "Портал:   http://localhost:8080   (с телефона: http://$(DEV_LAN_IP):8080)"
	@echo "Админка:  http://localhost:8080/$$(grep ^ADMIN_PATH .env | cut -d= -f2)/"

dev-down:
	$(DEV) down

dev-logs:
	$(DEV) logs -f --tail=100

dev-prepare:
	$(DEV) run --rm prepare $(ARGS)

hashpw-dev:
	@$(DEV) run --rm --no-deps --entrypoint api api hashpw

# ---------- сервер ----------
up: env
	$(COMPOSE) up -d --build

down:
	$(COMPOSE) down

restart:
	$(COMPOSE) restart

logs:
	$(COMPOSE) logs -f --tail=100

ps:
	$(COMPOSE) ps

prepare:
	$(COMPOSE) run --rm prepare $(ARGS)

check-media:
	$(COMPOSE) run --rm prepare --check

hashpw:
	@$(COMPOSE) run --rm --no-deps --entrypoint api api hashpw

# Копия базы на ходу (VACUUM INTO) в data/backups/
backup:
	$(COMPOSE) exec api api backup /data/backups/portal-$$(date +%Y%m%d-%H%M%S).db

# ---------- тесты ----------
test:
	docker run --rm -v $(PWD)/api:/src -w /src golang:1.24-bookworm go test -count=1 ./...

# Быстрая проверка работающего стенда (captive + API)
smoke:
	./scripts/smoke.sh $(or $(BASE),http://10.10.0.1)

load-test:
	docker run --rm -i --network host -v $(PWD)/tests/k6:/s grafana/k6 run \
		-e BASE=$(or $(BASE),http://10.10.0.1) -e VUS=$(or $(VUS),100) -e DURATION=$(or $(DURATION),30m) /s/hls-load.js
