# Local helper build only; the owner release flow selects the static toolchain.
CC ?= cc
CPPFLAGS ?=
CFLAGS ?= -O2 -std=c11 -Wall -Wextra -Werror -fstack-protector-strong
LDFLAGS ?= -static
TEST_LDFLAGS ?=

.PHONY: all syntax test clean
all: confine-helper

confine-helper: confine-helper.c
	$(CC) $(CPPFLAGS) $(CFLAGS) $(LDFLAGS) -o $@ $<

syntax:
	$(CC) $(CPPFLAGS) $(CFLAGS) -fsyntax-only confine-helper.c
	$(CC) $(CPPFLAGS) $(CFLAGS) -fsyntax-only confine-helper-test.c

confine-helper-test: confine-helper-test.c confine-helper.c
	$(CC) $(CPPFLAGS) $(CFLAGS) $(TEST_LDFLAGS) -o $@ confine-helper-test.c

test: confine-helper-test
	./confine-helper-test

clean:
	rm -f confine-helper confine-helper-test
