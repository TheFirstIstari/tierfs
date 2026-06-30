.PHONY: build install clean test cross

BINARY=tierfs
GO=go
ARCHS=linux/amd64 linux/arm64

build:
	$(GO) build -o $(BINARY) .

install: build
	install -m 755 $(BINARY) /usr/local/bin/
	install -m 644 dist/tierfs.service /etc/systemd/system/
	systemctl daemon-reload
	systemctl enable tierfs

clean:
	rm -f $(BINARY)

test:
	bash test/run.sh

cross:
	@for arch in $(ARCHS); do \
		GOOS=$${arch%/*} GOARCH=$${arch#*/} $(GO) build -o $(BINARY)-$${arch#*/} . ; \
		echo "built $(BINARY)-$${arch#*/}" ; \
	done
