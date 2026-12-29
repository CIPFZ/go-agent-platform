//go:build windows

// Command capturebench runs the remote desktop's video source without a
// viewer and reports what it costs: frames, bytes, the CPU time of this
// process and its garbage collection pauses. The encoder is a child process;
// measure the whole machine to include it.
//
//	capturebench -native -seconds 10 -frames frames.txt
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
	"time"
	"unsafe"

	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"golang.org/x/sys/windows"

	"github.com/CIPFZ/go-agent-platform/internal/actions/remote"
	"github.com/CIPFZ/go-agent-platform/internal/platform/win"
	"github.com/CIPFZ/go-agent-platform/internal/protocol"
)

var (
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")
	user32   = windows.NewLazySystemDLL("user32.dll")
	qpc      = kernel32.NewProc("QueryPerformanceCounter")
	qpf      = kernel32.NewProc("QueryPerformanceFrequency")
	metrics  = user32.NewProc("GetSystemMetrics")
)

// clock is the performance counter in seconds, comparable across processes.
func clock() float64 {
	var c, f int64
	_, _, _ = qpc.Call(uintptr(unsafe.Pointer(&c)))
	_, _, _ = qpf.Call(uintptr(unsafe.Pointer(&f)))
	return float64(c) / float64(f)
}

func cpu() time.Duration {
	var c, e, k, u windows.Filetime
	if windows.GetProcessTimes(windows.CurrentProcess(), &c, &e, &k, &u) != nil {
		return 0
	}
	ticks := func(f windows.Filetime) int64 { return int64(f.HighDateTime)<<32 | int64(f.LowDateTime) }
	return time.Duration((ticks(k) + ticks(u)) * 100)
}

func main() {
	native := flag.Bool("native", false, "prefer capturing in this process")
	seconds := flag.Float64("seconds", 10, "how long to run")
	fps := flag.Int("fps", 30, "frame rate")
	kbps := flag.Int("bitrate", 4050, "bitrate in kbit/s")
	ffmpeg := flag.String("ffmpeg", "", "ffmpeg executable; empty searches PATH")
	list := flag.String("frames", "", "write the time (performance counter, seconds) and size of every frame to this file")
	dump := flag.String("dump", "", "write the video to this file (H.264 byte stream)")
	check := flag.Bool("check", false, "only report the compositor and the duplication")
	flag.Parse()
	win.InitDPIAwareness()
	if *check {
		defer win.KeepDisplayOn()()
		time.Sleep(time.Second)
		start := time.Now()
		active := win.DisplayActive()
		fmt.Printf("display active: %v (%v for four flushes)\n", active, time.Since(start))
		d, err := win.NewDuplication(0, 0)
		if err != nil {
			log.Fatal(err)
		}
		defer d.Close()
		changes := 0
		for end := time.Now().Add(2 * time.Second); time.Now().Before(end); {
			if ok, err := d.Next(100*time.Millisecond, nil, func([]byte, int, []win.RECT) {}); err != nil {
				log.Fatal(err)
			} else if ok {
				changes++
			}
		}
		fmt.Printf("duplication: %dx%d system memory %v, %d changes in 2 s\n", d.Width, d.Height, d.SystemMemory, changes)
		return
	}
	if *ffmpeg == "" {
		*ffmpeg, _ = exec.LookPath("ffmpeg")
	}
	w, _, _ := metrics.Call(0)
	h, _, _ := metrics.Call(1)
	var out *bufio.Writer
	if *list != "" {
		f, err := os.Create(*list)
		if err != nil {
			log.Fatal(err)
		}
		defer f.Close()
		out = bufio.NewWriter(f)
		defer out.Flush()
	}
	var video *os.File
	if *dump != "" {
		f, err := os.Create(*dump)
		if err != nil {
			log.Fatal(err)
		}
		defer f.Close()
		video = f
	}
	depacketizer := &codecs.H264Packet{}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(*seconds*float64(time.Second)))
	defer cancel()
	var frames, bytes, size int
	var status remote.Status
	var first, start = time.Duration(0), time.Now()
	c0 := cpu()
	err := remote.NewSource(*ffmpeg, *native).Run(ctx, remote.Params{FPS: *fps, BitrateKbps: *kbps, Display: protocol.Rect{W: int(w), H: int(h)}},
		func(p *rtp.Packet) {
			if first == 0 {
				first = time.Since(start)
			}
			if video != nil {
				if b, err := depacketizer.Unmarshal(p.Payload); err == nil {
					_, _ = video.Write(b)
				}
			}
			n := len(p.Payload) + 12
			bytes += n
			size += n
			if p.Marker {
				frames++
				if out != nil {
					fmt.Fprintf(out, "%.6f %d\n", clock(), size)
				}
				size = 0
			}
		}, func(s remote.Status) { status = s })
	elapsed := time.Since(start)
	used := cpu() - c0
	var gc debug.GCStats
	gc.PauseQuantiles = make([]time.Duration, 2)
	debug.ReadGCStats(&gc)
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	res := map[string]any{"capture": status.Capture, "encoder": status.Encoder, "frames": frames, "fps": round(float64(frames) / (elapsed - first).Seconds()),
		"kbps": round(float64(bytes) * 8 / 1000 / (elapsed - first).Seconds()), "first_packet_ms": first.Milliseconds(),
		"self_cores": round(used.Seconds() / elapsed.Seconds()), "gc_runs": gc.NumGC, "gc_max_pause_us": gc.PauseQuantiles[1].Microseconds(), "go_heap_mb": mem.HeapSys >> 20}
	if err != nil {
		res["error"] = err.Error()
	}
	_ = json.NewEncoder(os.Stdout).Encode(res)
}

func round(f float64) float64 { return float64(int(f*1000+0.5)) / 1000 }
