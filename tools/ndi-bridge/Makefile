# Build with the NDI SDK for Linux (from ndi.video): make NDI_SDK="/path/to/NDI SDK for Linux"
# Only the SDK's include folder is used; the NDI runtime (libndi.so.6) is loaded when ndi-bridge runs.
NDI_SDK ?= $(HOME)/NDI SDK for Linux
CFLAGS ?= -O2 -Wall -Wextra
# These stop a program whose memory was overwritten, before it does harm.
HARDEN = -fstack-protector-strong -U_FORTIFY_SOURCE -D_FORTIFY_SOURCE=3 -fstack-clash-protection -fPIE
HARDENLINK = -pie -Wl,-z,relro,-z,now

ndi-bridge: ndi-bridge.c
	$(CC) $(CFLAGS) $(HARDEN) $(HARDENLINK) -I"$(NDI_SDK)/include" -o $@ $< -ldl -lpthread -lm

clean:
	rm -f ndi-bridge
