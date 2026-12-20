# ---------------------------------------------------------------------------
# TenderRadar — plain PostgreSQL + local filesystem storage
# ---------------------------------------------------------------------------
SHELL := /bin/bash
DEV   := docker compose
PROD  := docker compose -f docker-compose.prod.yml
OWNER_URL ?= postgres://tenderradar:dev_owner_pw@localhost:5432/tenderradar?sslmode=disable
APP_URL   ?= postgres://tenderradar_app:dev_app_pw@localhost:5432/tenderradar?sslmode=disable
STORAGE_ROOT ?= $(PWD)/data/storage
BACKUP_DIR   ?= $(PWD)/data/backups

.PHONY: accuracy a11y lighthouse help up down reset logs migrate status psql app-psql seed storage backup restore-drill test test-shared-db e2e load lint clean

help: ## show targets
	@grep -hE '^[a-zA-Z_-]+:.*?## ' $(MAKEFILE_LIST) | awk 'BEGIN{FS=":.*?## "}{printf "  \033[36m%-16s\033[0m %s\n", $$1, $$2}'

up: ## start the dev stack
	@mkdir -p data/storage data/backups
	$(DEV) up -d
	@echo ""
	@echo "postgres :5432 | redis :6379 | api :8080 | web :3000"
	@echo "storage  -> $(STORAGE_ROOT)  (bind-mounted, inspect with 'make storage')"

down: ## stop the dev stack (keeps volumes and ./data)
	$(DEV) down

reset: ## DESTROY local data (db + documents) and rebuild from scratch
	$(DEV) down -v
	rm -rf data/storage/*
	$(DEV) up -d postgres redis
	@sleep 6
	$(MAKE) migrate

logs: ## tail all logs
	$(DEV) logs -f --tail=100

migrate: ## apply backend/migrations/*.sql (owner role)
	MIGRATIONS_DIR=./backend/migrations DATABASE_OWNER_URL="$(OWNER_URL)" ./scripts/migrate.sh

status: ## show applied migrations
	DATABASE_OWNER_URL="$(OWNER_URL)" ./scripts/migrate.sh --status

psql: ## psql as the OWNER (migrations/debug)
	psql "$(OWNER_URL)"

app-psql: ## psql as the APP role (catches missing grants early)
	psql "$(APP_URL)"

seed: ## load sources + starter organizations + aliases
	psql "$(OWNER_URL)" -v ON_ERROR_STOP=1 -f ./backend/migrations/seed/0001_orgs_sources.sql

storage: ## size + file count of the local document store
	@if [ -d "$(STORAGE_ROOT)" ]; then \
	  echo "root:   $(STORAGE_ROOT)"; \
	  echo "files:  $$(find "$(STORAGE_ROOT)" -type f -not -path '*/tmp/*' | wc -l)"; \
	  echo "bytes:  $$(du -sb "$(STORAGE_ROOT)" 2>/dev/null | cut -f1)"; \
	  echo "newest:"; find "$(STORAGE_ROOT)" -type f -not -path '*/tmp/*' -printf '  %TY-%Tm-%Td %10s  %p\n' 2>/dev/null | sort -r | head -5; \
	else echo "no storage yet — run 'make up'"; fi

backup: ## pg_dump + documents archive -> ./data/backups
	@mkdir -p "$(BACKUP_DIR)"
	DATABASE_OWNER_URL="$(OWNER_URL)" BACKUP_DIR="$(BACKUP_DIR)" STORAGE_ROOT="$(STORAGE_ROOT)" ./scripts/backup.sh

restore-drill: ## restore newest backup into tenderradar_restore (proves it works)
	@latest=$$(ls -t "$(BACKUP_DIR)"/tenderradar-*.dump 2>/dev/null | head -1); \
	if [ -z "$$latest" ]; then echo "no dump in $(BACKUP_DIR) — run 'make backup' first"; exit 1; fi; \
	admin="$${OWNER_URL%/*}/postgres"; \
	psql "$$admin" -c "DROP DATABASE IF EXISTS tenderradar_restore;" >/dev/null; \
	psql "$$admin" -c "CREATE DATABASE tenderradar_restore;" >/dev/null; \
	TARGET_URL="$${OWNER_URL%/*}/tenderradar_restore" STORAGE_ROOT="/tmp/tr_restore_files_$$" \
	  ./scripts/restore.sh "$$latest"; \
	echo "drill OK — dropping tenderradar_restore"; \
	psql "$$admin" -c "DROP DATABASE tenderradar_restore;" >/dev/null; \
	rm -rf /tmp/tr_restore_files_* 2>/dev/null || true

build: ## compile api + worker binaries into backend/bin
	cd backend && go build -o bin/api ./cmd/api && go build -o bin/worker ./cmd/worker
	@echo "backend/bin/api · backend/bin/worker"

run-api: ## run the API against the local DB (foreground)
	DATABASE_URL="$(APP_URL)" JWT_SECRET="$${JWT_SECRET:-$(shell openssl rand -base64 48)}" \
	STORAGE_SIGN_KEY="$${STORAGE_SIGN_KEY:-$(shell openssl rand -base64 48)}" \
	STORAGE_ROOT="$(STORAGE_ROOT)" ADDR=:8080 \
	./backend/bin/api

verify-schema: ## run the SQL smoke tests (T1–T10) against the live DB
	psql "$(OWNER_URL)" -v ON_ERROR_STOP=1 -f ./backend/tests/sql/schema_smoke.sql

docker-build: ## build the backend image (api + worker)
	docker build -t tenderradar/backend:dev --build-arg VERSION=$$(git describe --tags --always 2>/dev/null || echo dev) ./backend

test: ## backend tests against a throwaway database built from migrations
	cd backend && go vet ./...
	cd backend && ./scripts/test_db.sh ./...

extract-test: ## extraction + export tests against a throwaway database (needs no network)
	cd backend && ./scripts/test_db.sh ./internal/extract/ ./internal/export/ ./internal/admin/

test-shared-db: ## backend tests against whatever TEST_DATABASE_URL points at (fast, muddier)
	cd backend && go test ./... -count=1

e2e: ## Playwright smoke test (needs the site on :3000 and the API on :8080)
	cd web && python3 e2e/smoke.py

extract-pass: ## run one extraction pass now instead of waiting for the schedule
	cd backend && ./bin/worker -extract-only

load: ## 50 rps against /api/v1/tenders, p95 must stay under 300 ms
	cd backend && go run ./cmd/loadtest -url http://127.0.0.1:8080/api/v1/tenders -rps 50 -duration 30s

lint: ## go vet
	cd backend && go vet ./...

clean: ## remove build artifacts and temp files (keeps db + data)
	rm -rf data/storage/tmp/* backend/tmp 2>/dev/null || true

# accuracy: replay the 100-record labelled set and hold the spec §10 thresholds.
accuracy:
	cd backend && go run ./cmd/accuracy -dir tests/accuracy -out ../docs/ACCURACY.md -fail-on-thresholds

# a11y: axe-core over seven pages at WCAG 2.1 AA (needs node deps: make a11y-deps).
a11y:
	python3 web/e2e/a11y.py

# lighthouse: performance/SEO/a11y/best-practices, mobile + simulated Slow 4G.
lighthouse:
	python3 web/e2e/lighthouse.py

# The two audits need axe-core and Lighthouse from npm; they are dev tools, not
# runtime dependencies, so they live outside the app's package.json.
a11y-deps:
	npm --prefix tools install --no-audit --no-fund lighthouse axe-core
