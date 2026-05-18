package encoder

import (
	"fmt"
	"testing"
)

// DefaultFFmpegArgv must pace the raw-PCM input at real time with -re placed
// BEFORE -i. Without this the pipeline has no real-time clock: mpv's --ao=pcm
// dumps a whole track ~384x real time, bursting past the broadcaster
// (drop-on-full -> choppy) and making server-side pause/seek inaudible. This
// test locks the regression.
func TestDefaultFFmpegArgvPacesInputWithRe(t *testing.T) {
	argv := DefaultFFmpegArgv("ffmpeg", "/run/musicsync/r.pcm")

	idx := func(tok string) int {
		for i, a := range argv {
			if a == tok {
				return i
			}
		}
		return -1
	}

	re, in := idx("-re"), idx("-i")
	if re < 0 {
		t.Fatalf("-re missing from ffmpeg argv: %v", argv)
	}
	if in < 0 {
		t.Fatalf("-i missing from ffmpeg argv: %v", argv)
	}
	if re > in {
		t.Fatalf("-re must precede -i (it is an input option); got -re@%d -i@%d: %v", re, in, argv)
	}
	// -re only paces when it applies to the raw s16le input, so it must also
	// precede the input format/-i group.
	if f := idx("-f"); f < 0 || re > f {
		t.Fatalf("-re must precede the first -f (input format); -re@%d -f@%d: %v", re, f, argv)
	}
	if argv[in+1] != "/run/musicsync/r.pcm" {
		t.Fatalf("-i target = %q, want the FIFO path", argv[in+1])
	}
	// Sanity: still produces an MP3 stream on stdout (tail: -f mp3 -).
	if n := len(argv); n < 3 || argv[n-3] != "-f" || argv[n-2] != "mp3" || argv[n-1] != "-" {
		t.Fatalf("argv must emit mp3 to stdout; tail=%v", argv[len(argv)-3:])
	}
	// Input rate/channels match the s16le PCM contract.
	want := map[string]string{"-ar": fmt.Sprint(SampleRate), "-ac": fmt.Sprint(Channels)}
	for flag, val := range want {
		i := idx(flag)
		if i < 0 || i > in || argv[i+1] != val {
			t.Fatalf("%s must be an input option = %s; argv=%v", flag, val, argv)
		}
	}
}
