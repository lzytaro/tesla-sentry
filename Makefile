.PHONY: embed-web test build-gateway run-demo build-openwrt ios-gen ios-build clean

embed-web:
	mkdir -p gateway/internal/webassets/dist
	cp web/index.html web/logo.svg gateway/internal/webassets/dist/

test: embed-web
	cd gateway && go test -v ./...

build-gateway: embed-web
	cd gateway && go build -o bin/sentry-gateway ./cmd/sentry-gateway

run-demo: build-gateway
	./gateway/bin/sentry-gateway -seed-demo -storage ./tmp-demo/TeslaCam -data-dir ./tmp-demo/data -admin-addr 127.0.0.1:8080

build-openwrt:
	sh deploy/openwrt/scripts/build-openwrt.sh

ios-gen:
	cd ios && xcodegen generate

ios-build: ios-gen
	xcodebuild -project ios/TeslaSentry.xcodeproj -scheme TeslaSentry -destination 'generic/platform=iOS Simulator' CODE_SIGNING_ALLOWED=NO build

clean:
	rm -rf dist gateway/bin tmp-demo ios/TeslaSentry.xcodeproj
