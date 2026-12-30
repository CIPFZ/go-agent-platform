package remote

// Colours are BT.709 limited range in every pipeline, and the video says so.
// Without that a browser takes HD video for BT.709 whatever it is, and
// ffmpeg converts to BT.601 by default: pure green came out as 0,215,1.
const (
	// ToNV12 converts BGRA frames for the encoder. Measured against a plain
	// format=nv12 at a nominal 60: the same frame rate for 1.25 instead of
	// 1.8 cores.
	ToNV12 = "scale=flags=fast_bilinear:threads=4:out_color_matrix=bt709:out_range=tv,format=nv12"
	// H264Filters names the colours in the stream and repeats its parameter
	// sets with every keyframe, for viewers who join there.
	H264Filters = "h264_metadata=colour_primaries=1:transfer_characteristics=1:matrix_coefficients=1:video_full_range_flag=0,dump_extra=freq=keyframe"
)
