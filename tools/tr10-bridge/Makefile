# make                      without JPEG XS
# make SVT=/path/to/SVT-JPEG-XS   with it (built there as a static library, see README)
CFLAGS ?= -O3 -Wall -Wextra
# These stop a program whose memory was overwritten, before it does harm.
HARDEN = -fstack-protector-strong -U_FORTIFY_SOURCE -D_FORTIFY_SOURCE=3 -fstack-clash-protection -fPIE
HARDENLINK = -pie -Wl,-z,relro,-z,now
SRC = wire.c merge.c fec.c pep.c jxs.c codec.c sound.c places.c aes3.c anc.c process.c send.c receive.c
LIBS = -lpthread -lm
# Encryption (TR-10-13) needs OpenSSL's libcrypto: make PEP="-DHAVE_PEP -lcrypto"
LIBS += $(PEP)
ifdef SVT
JXS = -DHAVE_JXS -I"$(SVT)/Source/API"
LIBS := "$(SVT)/Bin/Release/libSvtJpegxs.a" $(LIBS)
endif

tr10-bridge: tr10-bridge.c $(SRC) bridge.h
	$(CC) -std=gnu11 $(CFLAGS) $(HARDEN) $(HARDENLINK) $(JXS) -o $@ tr10-bridge.c $(SRC) $(LIBS)

test: test.c $(SRC) bridge.h
	$(CC) -std=gnu11 $(CFLAGS) $(JXS) -o tr10-test test.c $(SRC) $(LIBS)
	./tr10-test

clean:
	rm -f tr10-bridge tr10-test
.PHONY: test clean
