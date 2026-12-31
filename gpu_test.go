package main

import (
	"strings"
	"testing"
)

func withChains(t *testing.T, chains ...string) {
	old := hwChains
	hwChains = map[string]bool{}
	for _, c := range chains {
		hwChains[c] = true
	}
	t.Cleanup(func() { hwChains = old })
}

func vfOf(args []string) string {
	for i, a := range args {
		if a == "-vf" {
			return args[i+1]
		}
	}
	return ""
}

func TestGPUChain(t *testing.T) {
	withChains(t, "nvidia|h264", "nvidia|mpeg2video", "intel|h264", "vaapi|h264")
	hd := Program{Video: "h264", PixFmt: "yuv420p", Height: 1080, FPS: 25, Interlaced: true}
	sd := Program{Video: "mpeg2video", PixFmt: "yuv420p", Height: 576, FPS: 25, Interlaced: true}
	pro := Program{Video: "h264", PixFmt: "yuv422p10le", Height: 1080, FPS: 25}
	ndi := Program{Video: "rawvideo", PixFmt: "uyvy422", Height: 1080, FPS: 25, ndi: true}

	if !gpuChain("nvidia", hd) || !gpuChain("nvidia", sd) || !gpuChain("intel", hd) {
		t.Error("formats that passed the start-up test must stay on the GPU")
	}
	if gpuChain("intel", sd) || gpuChain("cpu", hd) || gpuChain("nvidia", pro) || gpuChain("nvidia", ndi) {
		t.Error("untested codecs, the processor, 4:2:2 10-bit and raw NDI pictures must not use the GPU chain")
	}
	for enc, want := range map[string][]string{
		"nvidia": {"yadif_cuda=mode=send_frame:deint=interlaced,", "scale_cuda=w='trunc(1080*dar/2)*2':h=1080,setsar=1"},
		"vaapi":  {"deinterlace_vaapi=rate=frame:auto=1,", "scale_vaapi=w='trunc(1080*dar/2)*2':h=1080:format=nv12,setsar=1"},
		"intel":  {"deinterlace_vaapi=", "scale_vaapi=", ",hwmap=derive_device=qsv,format=qsv"},
	} {
		got := vfOf(videoArgs(enc, hd, 0))
		for _, w := range want {
			if !strings.Contains(got, w) {
				t.Errorf("%s filter %q lacks %q", enc, got, w)
			}
		}
		if strings.Contains(got, "hwupload") {
			t.Errorf("%s: a GPU chain must not upload: %s", enc, got)
		}
	}
	if got := vfOf(videoArgs("nvidia", pro, 0)); !strings.HasPrefix(got, "scale=") || !strings.HasSuffix(got, "format=yuv420p") {
		t.Errorf("processor filter for 4:2:2: %s", got)
	}
	if got := vfOf(videoArgs("vaapi", sd, 0)); !strings.HasSuffix(got, "format=nv12,hwupload") {
		t.Errorf("VA-API without a chain for MPEG-2 uploads processor pictures: %s", got)
	}
	if got := strings.Join(videoArgs("nvidia", hd, 0), " "); !strings.Contains(got, "-preset p2") {
		t.Errorf("NVENC preset: %s", got)
	}
	if got := strings.Join(hwInputArgs("intel"), " "); got != "-hwaccel vaapi -hwaccel_device /dev/dri/renderD128 -hwaccel_output_format vaapi" {
		t.Errorf("Intel input: %s", got)
	}
}

func TestNDIPictureArgs(t *testing.T) {
	h264 := &Program{Video: "h264", PixFmt: "yuv420p", Width: 1920, Height: 1080, FPS: 60}
	small := &Program{Video: "h264", PixFmt: "yuv420p", Width: 1920, Height: 1080, FPS: 25}
	interlaced := &Program{Video: "mpeg2video", PixFmt: "yuv420p", Width: 1920, Height: 1080, FPS: 50, Interlaced: true}
	cases := []struct {
		hw        string
		info      *Program
		converted bool
		before    string
		filter    string
	}{
		{"nvidia", h264, false, "-hwaccel cuda -hwaccel_output_format cuda", "scale_cuda=format=yuv420p,hwdownload,format=yuv420p"},
		{"nvidia", interlaced, true, "-hwaccel cuda -hwaccel_output_format cuda", "scale_cuda=format=yuv420p,hwdownload,format=yuv420p"},
		{"intel", h264, true, "-hwaccel vaapi -hwaccel_device /dev/dri/renderD128 -hwaccel_output_format vaapi", "scale_vaapi=format=nv12:out_range=tv,hwdownload,format=nv12,format=yuv420p"},
		{"nvidia", interlaced, false, "-threads 2", "bwdif=mode=send_frame:deint=interlaced,format=yuv420p"},
		{"", h264, false, "-threads 2", "format=yuv420p"},
		{"nvidia", small, true, "-threads 2", "format=yuv420p"},
		{"nvidia", nil, false, "-threads 2", "format=yuv420p"},
	}
	for i, c := range cases {
		before, filter := ndiPictureArgs(c.hw, c.info, c.converted)
		if strings.Join(before, " ") != c.before || filter != c.filter {
			t.Errorf("case %d: got %q %q", i, before, filter)
		}
	}
}

// Raw pictures of NDI and OMT are converted on the chip where the start-up test worked.
func TestRawChain(t *testing.T) {
	raw := Program{Video: "rawvideo", PixFmt: "uyvy422", Width: 1920, Height: 1080, FPS: 60, ndi: true}
	filter := func(p Program, encoder string) string { return videoArgs(encoder, p, 720)[1] }
	for _, on := range []bool{false, true} {
		withChains(t, map[bool][]string{true: {"vaapi|uyvy422"}}[on]...)
		if f := filter(raw, "vaapi"); strings.Contains(f, "hwupload,scale_vaapi=") != on || !strings.HasPrefix(f, "setparams=range=tv:color_primaries=bt709") {
			t.Errorf("chain %v: %s", on, f)
		}
	}
	other := raw
	other.Interlaced = true
	rgb := raw
	rgb.PixFmt = "bgra"
	for _, f := range []string{filter(other, "vaapi"), filter(rgb, "vaapi"), filter(raw, "cpu"), filter(raw, "nvidia")} {
		if strings.Contains(f, "scale_vaapi") {
			t.Errorf("not for the chip: %s", f)
		}
	}
}
