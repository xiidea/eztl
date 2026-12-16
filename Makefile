SHELL := /bin/bash
IMAGE ?= eztl:local
PG_TEST_PORT ?= 55432
PG_TEST_DSN ?= postgres://etl:etl@127.0.0.1:$(PG_TEST_PORT)/etl?sslmode=disable
COMPOSE := docker compose -f deploy/docker/docker-compose.yml

.PHONY: web-install web-test web-build web-serve run-admin build test test-race test-integration pg-up pg-down vet fmt validate seed-sqlite run-local run-replicas docker-build compose-up compose-down k8s-apply clean

build:            ## Build the binary into ./bin/eztl
	CGO_ENABLED=0 go build -trimpath -o bin/eztl ./cmd/eztl

fmt:
	gofmt -w .

vet:
	go vet ./...

test:             ## Unit + SQLite integration tests
	go test ./...

test-race:        ## Same, with the race detector (concurrency / lease contention)
	go test -race -count=1 ./...

pg-up:            ## Throwaway PostgreSQL for integration tests
	@docker rm -f eztl-pg-test >/dev/null 2>&1 || true
	docker run -d --rm --name eztl-pg-test -e POSTGRES_USER=etl -e POSTGRES_PASSWORD=etl -e POSTGRES_DB=etl \
		-p $(PG_TEST_PORT):5432 postgres:17-alpine >/dev/null
	@for i in $$(seq 1 60); do docker exec eztl-pg-test pg_isready -U etl -d etl >/dev/null 2>&1 && break; sleep 1; done
	@sleep 2

pg-down:
	docker rm -f eztl-pg-test >/dev/null 2>&1 || true

test-integration: pg-up  ## Everything, incl. PostgreSQL variants (-tags integration), with -race
	ETL_TEST_POSTGRES_DSN='$(PG_TEST_DSN)' go test -race -count=1 -tags integration ./... ; \
		status=$$?; $(MAKE) pg-down; exit $$status

validate: build   ## Validate the local config
	ETL_CONFIG=configs/local-sqlite.yaml ./bin/eztl -validate

seed-sqlite:      ## Create ./data/{source,warehouse}.db for configs/local-sqlite.yaml
	@mkdir -p data
	@rm -f data/source.db* data/warehouse.db* data/state.db*
	sqlite3 data/source.db "CREATE TABLE orders (id INTEGER PRIMARY KEY, email TEXT, status TEXT, amount TEXT); \
		WITH RECURSIVE g(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM g WHERE i < 5000) \
		INSERT INTO orders SELECT i, 'user'||i||'@example.com', \
		  CASE i % 4 WHEN 0 THEN 'draft' WHEN 1 THEN 'paid' WHEN 2 THEN 'shipped' ELSE 'refunded' END, (i*7 % 1000)||'.25' FROM g;"
	sqlite3 data/warehouse.db "CREATE TABLE orders (id INTEGER PRIMARY KEY, email TEXT, status TEXT, amount REAL, etl_run_key TEXT);"

run-local: build  ## Run one instance against SQLite files
	ETL_CONFIG=configs/local-sqlite.yaml ./bin/eztl

run-replicas: build  ## Run 3 local processes sharing the SQLite state store (Ctrl-C to stop)
	@trap 'kill 0' INT TERM; \
	for i in 1 2 3; do \
		ETL_CONFIG=configs/local-sqlite.yaml ETL_INSTANCE_ID=local-$$i ETL_HTTP_ADDR=127.0.0.1:808$$i ./bin/eztl & \
	done; wait

docker-build:
	docker build -t $(IMAGE) .

compose-up:       ## PostgreSQL + admin API + console (http://localhost:8080) + 3 workers
	deploy/docker/generate-secrets.sh
	$(COMPOSE) up --build -d

compose-down:
	$(COMPOSE) down -v

k8s-apply:        ## Apply manifests (edit deploy/k8s/secret.yaml first!)
	kubectl apply -k deploy/k8s

clean:
	rm -rf bin data

web-install:      ## Install console dependencies
	cd web && npm ci --no-fund --no-audit

web-test:         ## Console: prettier check + Vitest
	cd web && npx prettier --check "src/**/*.{ts,html,css}" && npx ng test --watch=false

web-build:        ## Console production build (web/dist)
	cd web && npx ng build

web-serve:        ## Console dev server on http://localhost:4200 (API on :8090)
	cd web && npx ng serve

run-admin: build  ## Admin API on :8090 against the local SQLite state (dev secrets!)
	ETL_CONFIG=configs/local-sqlite.yaml ETL_AUTH_LOCAL_ENABLED=true \
	ETL_AUTH_JWT_SECRET=dev-only-jwt-secret-0123456789abcdef0123 \
	ETL_CRYPTO_KEY=$${ETL_CRYPTO_KEY:-ZGV2LW9ubHkta2V5LWRvLW5vdC11c2UtaW4tcHJvZCE=} \
	ETL_AUTH_BOOTSTRAP_USERNAME=admin ETL_AUTH_BOOTSTRAP_PASSWORD=change-me-at-first-login \
	ETL_ADMIN_HTTP_ADDR=127.0.0.1:8090 ETL_ADMIN_CORS_ORIGINS=http://localhost:4200 ./bin/eztl admin
