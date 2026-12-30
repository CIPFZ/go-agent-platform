package remote

import (
	"bytes"
	"image"
	"os"
	"os/exec"
	"slices"
	"testing"
)

// TestColours encodes plain colours the two ways the pipelines do and has
// ffmpeg decode them by what the stream says about itself, as a browser
// does.
func TestColours(t *testing.T) {
	ffmpeg := os.Getenv("FFMPEG")
	if ffmpeg == "" {
		t.Skip("FFMPEG is not set")
	}
	const w, h = 1280, 720
	run := func(in []byte, args ...string) []byte {
		t.Helper()
		cmd := exec.Command(ffmpeg, append([]string{"-hide_banner", "-loglevel", "error"}, args...)...)
		var stderr bytes.Buffer
		cmd.Stdin, cmd.Stderr = bytes.NewReader(in), &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%v: %s", err, stderr.String())
		}
		return out
	}
	for _, c := range [][3]byte{{255, 0, 0}, {0, 255, 0}, {0, 0, 255}, {255, 0, 255}, {40, 120, 200}} {
		src := bytes.Repeat([]byte{c[2], c[1], c[0], 255}, w*h)
		pic := newNV12(w, h)
		pic.convert(src, w*4, image.Rect(0, 0, w, h))
		x264 := []string{"-c:v", "libx264", "-preset", "ultrafast", "-tune", "zerolatency", "-pix_fmt", "nv12", "-bsf:v", H264Filters, "-f", "h264", "-"}
		raw := func(format string, filter ...string) []string {
			return slices.Concat([]string{"-f", "rawvideo", "-s", "1280x720", "-pix_fmt", format, "-i", "-"}, filter, x264)
		}
		for name, h264 := range map[string][]byte{
			"converted here":      run(pic.pix, raw("nv12")...),
			"converted by ffmpeg": run(src, raw("bgra", "-vf", ToNV12)...),
		} {
			rgb := run(h264, "-f", "h264", "-i", "-", "-frames:v", "1", "-f", "rawvideo", "-pix_fmt", "rgb24", "-")
			got := rgb[(h/2*w+w/2)*3:][:3]
			for i := range got {
				if d := int(got[i]) - int(c[i]); d < -6 || d > 6 {
					t.Errorf("%s: %v came out as %v", name, c, got)
					break
				}
			}
		}
	}
}
