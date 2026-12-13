CC ?= gcc
CFLAGS ?= -std=c11 -O2 -Wall -Wextra -Werror
LDFLAGS ?= -lpthread

all: libvk_amd_apu_dra.so

libvk_amd_apu_dra.so: vk_amd_apu_dra.c
	$(CC) $(CFLAGS) -shared -fPIC -fvisibility=hidden -Wl,-Bsymbolic -o $@ $< $(LDFLAGS)

tests/layer_unit_test: tests/layer_unit_test.c libvk_amd_apu_dra.so
	$(CC) $(CFLAGS) -o $@ tests/layer_unit_test.c -ldl

tests/vk_gtt_stress: tests/vk_gtt_stress.c
	$(CC) $(CFLAGS) -o $@ $< -lvulkan

test: tests/layer_unit_test
	./tests/layer_unit_test ./libvk_amd_apu_dra.so

clean:
	rm -f libvk_amd_apu_dra.so tests/layer_unit_test tests/vk_gtt_stress

.PHONY: all test clean
