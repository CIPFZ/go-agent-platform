package remote

import "strconv"

func kbps(p Params) string { return strconv.Itoa(p.BitrateKbps) + "k" }

func join(parts ...[]string) []string {
	var out []string
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

// finestQP is the best quality the encoder may spend bits on.
const finestQP = 16

// nativeCandidates capture with Desktop Duplication in this process and use
// ffmpeg as the encoder only (docs/remote-desktop-design.md 10). Frames arrive
// with their own timestamps, and a keyframe is forced where one was asked
// for.
//
// Only libx264 so far. The encoder takes the frame rate that spreads the
// bitrate from the input's timestamp resolution, 2000 a second, and then
// starves every frame; libx264 can be told the real one, h264_qsv,
// h264_nvenc and h264_amf cannot.
func nativeCandidates() []candidate {
	return []candidate{
		{name: "native+libx264", capture: "native", encoder: "libx264", live: true, needs: []string{"libx264"}, grab: newDuplicationGrabber,
			args: func(p Params) []string {
				// Not -fflags nobuffer: it drops the first frame, and on a
				// still desktop there is no second one.
				return []string{"-probesize", "32", "-analyzeduration", "0", "-thread_queue_size", "1", "-f", "ivf", "-i", "pipe:0",
					"-fps_mode", "passthrough", "-enc_time_base", "1:" + strconv.Itoa(ivfTicksPerSecond),
					"-c:v", "libx264", "-preset", "ultrafast", "-tune", "zerolatency", "-pix_fmt", "nv12",
					// A wheel notch moves text further than the preset's 16
					// pixels of motion search. Measured on scrolling text:
					// 22 instead of 14 dB at a lower bitrate, for one more
					// millisecond of CPU per frame.
					// qpmin ends the refinement of a still picture where more
					// bits stop being visible.
					"-x264-params", "fps=" + strconv.Itoa(p.FPS) + ":me=umh:merange=64:qpmin=" + strconv.Itoa(finestQP),
					"-g", "100000", "-forced-idr", "1", "-force_key_frames", keyframeExpr,
					"-b:v", kbps(p), "-maxrate", kbps(p), "-bufsize", strconv.Itoa(p.BitrateKbps/2) + "k"}
			}},
	}
}
