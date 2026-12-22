.PHONY: build web test demo

build:
	go build -o ./im-copilot ./cmd/im-copilot

# Rebuild the embedded console (output: internal/server/web/dist, committed).
web:
	cd web && npm ci && npm run build

test:
	go test -race ./...

demo: build
	./im-copilot demo
