# Build with the NDI SDK for Linux (from ndi.video): make NDI_SDK="/path/to/NDI SDK for Linux"
# Only the SDK's include folder is used; the NDI runtime (libndi.so.6) is loaded when ndi-bridge runs.
NDI_SDK ?= $(HOME)/NDI SDK for Linux
CFLAGS ?= -O2 -Wall -Wextra

ndi-bridge: ndi-bridge.c
	$(CC) $(CFLAGS) -I"$(NDI_SDK)/include" -o $@ $< -ldl -lpthread -lm

clean:
	rm -f ndi-bridge
