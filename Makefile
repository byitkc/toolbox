# Build and install the toolbox Go utilities into $(BINDIR) (default /usr/bin).
# sleepyboot needs root, so it lives in a system directory: build as yourself,
# then install with sudo.
#
#   make                build the Go tools into ./bin
#   sudo make install   install them (run `make` first so root doesn't build)
#   sudo make uninstall remove what install put in $(BINDIR)
#   make clean          remove ./bin

PREFIX ?= /usr
BINDIR ?= $(PREFIX)/bin

GO_TOOLS := sleepyboot

.PHONY: all build install uninstall clean

all: build

build: $(addprefix bin/,$(GO_TOOLS))

bin/sleepyboot: go.mod go.sum $(wildcard virt/sleepyboot/*.go)
	go build -o $@ ./virt/sleepyboot

install: build
	install -d $(BINDIR)
	install -m 755 $(addprefix bin/,$(GO_TOOLS)) $(BINDIR)/

uninstall:
	rm -f $(addprefix $(BINDIR)/,$(GO_TOOLS))

clean:
	rm -rf bin
