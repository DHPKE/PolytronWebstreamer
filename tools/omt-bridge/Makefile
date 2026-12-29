# make VMX=/path/to/libvmx   (https://github.com/openmediatransport/libvmx, MIT licence)
# libvmx is built into omt-bridge. It is written for clang and Microsoft's
# compiler: DECLSPEC lets g++ read it too. In its thread_tasks.h a waiting
# thread could go on too early after a spurious wake-up, so the "if" becomes a
# "while" in the copy that is built.
VMX ?= libvmx
CFLAGS ?= -O2 -Wall -Wextra
VMXFLAGS ?= -O3
DECLSPEC = '-D__declspec(x)=OMT_\#\#x' '-DOMT_align(n)=__attribute__((aligned(n)))' '-DOMT_dllexport=__attribute__((visibility("default")))'
ifeq ($(shell uname -m),x86_64)
OBJ = build/vmxcodec.o build/vmxcodec_x86.o build/vmxcodec_avx2.o
ARCH = -msse4.2 -mlzcnt -mbmi
build/vmxcodec_avx2.o: ARCH = -mavx2 -mlzcnt -mbmi
else
OBJ = build/vmxcodec.o build/vmxcodec_arm.o
endif

omt-bridge: omt-bridge.c $(OBJ)
	$(CC) -std=gnu11 $(CFLAGS) -Ibuild/src -o $@ $< $(OBJ) -lstdc++ -lpthread -lm

build/src/vmxcodec.h: $(VMX)/src/vmxcodec.h
	mkdir -p build/src
	cp $(VMX)/src/*.h $(VMX)/src/*.cpp build/src/
	sed -i '/void Join()/,/complete.wait/ s/if (queue.size() > 0)/while (queue.size() > 0)/' build/src/thread_tasks.h
	grep -q 'while (queue.size() > 0)' build/src/thread_tasks.h

build/%.o: build/src/vmxcodec.h
	$(CXX) -std=c++17 $(VMXFLAGS) $(ARCH) $(DECLSPEC) -w -c build/src/$*.cpp -o $@

clean:
	rm -rf omt-bridge build
.PHONY: clean
