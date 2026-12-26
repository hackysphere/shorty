build: build-amd64 build-arm64 build-i386 build-armv7

build-amd64:
	GOOS=linux CGO_ENABLED=0 GOARCH=amd64 go build -v -ldflags "-w -s" -trimpath -o build/shorty-amd64

build-arm64:
	GOOS=linux CGO_ENABLED=0 GOARCH=arm64 go build -v -ldflags "-w -s" -trimpath -o build/shorty-arm64

build-i386:
	GOOS=linux CGO_ENABLED=0 GOARCH=386 go build -v -ldflags "-w -s" -trimpath -o build/shorty-i386

build-armv7:
	GOOS=linux CGO_ENABLED=0 GOARCH=arm go build -v -ldflags "-w -s" -trimpath -o build/shorty-armv7
