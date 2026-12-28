package livetv

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// describedOnce is a stream of six one-second groups whose picture description stands in
// front of the first and the fifth only, cut in front of each group. Every group begins with
// a picture that is marked as a place to begin.
func describedOnce(t *testing.T, codec string) [][]byte {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("needs ffmpeg")
	}
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		if out, err := exec.CommandContext(t.Context(), ffmpeg, append([]string{"-hide_banner", "-v", "error", "-y"}, args...)...).CombinedOutput(); err != nil {
			t.Skipf("this ffmpeg can't make the stream: %v %s", err, out)
		}
	}
	encoder, params := "libx264", []string{"-x264-params", "keyint=25:min-keyint=25:scenecut=0:nal-hrd=vbr:aud=1"}
	if codec == "hevc" {
		encoder, params = "libx265", []string{"-x265-params", "keyint=25:min-keyint=25:scenecut=0:repeat-headers=1:log-level=none"}
	}
	whole := filepath.Join(dir, "whole.ts")
	run(slices.Concat([]string{"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=25:duration=6", "-pix_fmt", "yuv420p", "-threads", "1", "-c:v", encoder, "-preset", "ultrafast", "-bf", "2", "-b:v", "1M", "-maxrate", "1M", "-bufsize", "1M"}, params, []string{whole})...)
	ts, err := os.ReadFile(whole)
	if err != nil {
		t.Fatal(err)
	}
	pieces := splitTS(ts, 700*time.Millisecond)
	if len(pieces) != 6 {
		t.Fatalf("%d pieces", len(pieces))
	}
	for _, i := range []int{1, 2, 3, 5} {
		pieces[i] = undescribed(pieces[i], codec)
	}
	return pieces
}

// undescribed marks the descriptions in a piece as stuffing.
func undescribed(piece []byte, codec string) []byte {
	piece = slices.Clone(piece)
	for i := 0; i+3 < len(piece); i++ {
		if piece[i] != 0 || piece[i+1] != 0 || piece[i+2] != 1 {
			continue
		}
		switch n := &piece[i+3]; {
		case codec == "h264" && (*n == 0x67 || *n == 0x68):
			*n = 12
		case codec == "hevc" && (*n == 0x40 || *n == 0x42 || *n == 0x44):
			*n = 38 << 1
		}
	}
	return piece
}

// A copied piece can begin at a picture whose description stands in the piece before. Alone
// nothing in it can be decoded, and a sound channel went to an encoder for that. It is judged
// behind what stands before it. What is really broken is still found.
func TestAPieceWithoutItsDescriptionIsJudgedBehindTheOneBefore(t *testing.T) {
	for _, codec := range []string{"h264", "hevc"} {
		t.Run(codec, func(t *testing.T) {
			pieces := describedOnce(t, codec)
			ffmpeg, _ := exec.LookPath("ffmpeg")
			broken := func(b []byte) []byte {
				at := len(b) / tsPacket * 2 / 3 * tsPacket
				return append(append([]byte(nil), b[:at]...), b[at+20*tsPacket:]...)
			}
			if damaged, kinds := decodedDamage(t.Context(), ffmpeg, nil, [][]byte{pieces[1]}); !damaged {
				t.Fatalf("the second piece can be decoded alone: %s", kinds)
			}
			type step struct {
				data   []byte
				judged bool
				broken bool
				disc   bool
			}
			for _, tc := range []struct {
				name  string
				steps []step
			}{
				{"sound", []step{{pieces[0], true, false, false}, {pieces[1], true, false, false}, {pieces[2], true, false, false}, {pieces[3], true, false, false}, {pieces[4], true, false, false}, {pieces[5], true, false, false}}},
				{"packets are missing in the third", []step{{pieces[0], true, false, false}, {pieces[1], true, false, false}, {broken(pieces[2]), true, true, false}, {pieces[3], true, false, false}}},
				{"packets are missing in the first", []step{{broken(pieces[0]), true, true, false}, {pieces[1], true, false, false}, {pieces[2], true, false, false}}},
				{"nothing stands before", []step{{pieces[1], false, false, false}, {pieces[2], false, false, false}, {pieces[4], true, false, false}, {broken(pieces[5]), true, true, false}}},
				{"another stream in between", []step{{pieces[0], true, false, false}, {pieces[2], false, false, true}, {pieces[3], false, false, false}}},
				{"the description comes in the middle", []step{{append(append([]byte(nil), pieces[3]...), pieces[4]...), true, false, false}, {pieces[5], true, false, false}}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					p := &relayProducer{}
					for i, st := range tc.steps {
						if st.disc {
							p.described = nil
						}
						before, piece := p.judged(&ownedSegment{ext: "ts", data: st.data, format: mediaFormat{video: codec}})
						if (piece != nil) != st.judged {
							t.Fatalf("piece %d is judged: %v", i, piece != nil)
						}
						if piece == nil {
							continue
						}
						if damaged, kinds := decodedDamage(t.Context(), ffmpeg, before, piece); damaged != st.broken {
							t.Fatalf("piece %d is broken: %v (%s)", i, damaged, kinds)
						}
					}
				})
			}
		})
	}
}

// The log says how many lines of each kind there were.
func TestDamageIsLoggedByKind(t *testing.T) {
	var scan segmentDamageScanner
	_, _ = scan.Write([]byte("[h264 @ 0x7f1] non-existing SPS 0 referenced in buffering period\n" +
		"[h264 @ 0x7f1] non-existing PPS 0 referenced\n[h264 @ 0x7f2] non-existing PPS 12 referenced\n    Last message repeated 3 times\n[h264 @ 0x7f1] no frame!\n"))
	if damaged, _ := scan.result(); !damaged || scan.kinds() != "5x non-existing PPS # referenced; 1x no frame!; 1x non-existing SPS # referenced in buffering period" {
		t.Fatalf("%v: %s", damaged, scan.kinds())
	}
	if !strings.Contains(scan.firstSample, "SPS") {
		t.Fatal(scan.firstSample)
	}
}
