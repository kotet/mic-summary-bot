.PHONY: all build build-pi test test-full lint format tidy clean

BINARY := mic-summary-bot
PKG := ./cmd/mic-summary-bot

all: build

# 開発機向けのビルド
build:
	go build -o $(BINARY) $(PKG)

# Raspberry Pi Zero / Zero W（ARMv6）向けのクロスコンパイル
build-pi:
	CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=6 go build -trimpath -ldflags="-s -w" -o $(BINARY)-armv6 $(PKG)

test:
	go test ./...

# integration ビルドタグ付きのテスト（Mastodon への実投稿を含む。環境変数が無ければスキップ）
test-full:
	go test -tags=integration ./...

lint:
	go vet ./...
	go vet -tags=integration ./...

format:
	go fmt ./...

tidy:
	go mod tidy

clean:
	rm -f $(BINARY) $(BINARY)-armv6
