// Package config parses the vm-agent command line (spec section 4.3).
package config

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Config is the parsed command line.
type Config struct {
	Listen          string
	AllowedHosts    []string
	AuthTokenFile   string
	AuditLog        string
	AuditMaxSize    int64
	AuditMaxFiles   int
	AuditVerbose    bool
	Supervise       bool
	ExecAllowlist   string
	ExecDenylist    string
	DedupWindow     time.Duration
	MaxConcurrency  int
	Roots           []string
	FFmpeg          string
	RecordDir       string
	RecordQuota     int64
	RecordRetention time.Duration
	JobDir          string
	JobRetention    time.Duration

	// Optional object-storage uploader for recordings (spec 13.3).
	UploadS3Endpoint      string
	UploadS3Bucket        string
	UploadS3Prefix        string
	UploadS3AccessKeyFile string
	UploadS3SecretKeyFile string
	UploadS3Insecure      bool

	// Web remote desktop (docs/remote-desktop-design.md).
	Remote            bool
	RemoteUDPPort     int
	RemoteTCPPort     int
	RemoteIdleRelease time.Duration
	// RemoteNativeCapture has this process capture the desktop; ffmpeg does
	// it where that fails, or always if this is off.
	RemoteNativeCapture bool

	// The secure desktop service and its helper (internal/securedesk).
	DesktopService bool
	DesktopHelper  bool
}

// DefaultBaseDir is the per-user state root used by the defaults: the user
// temporary directory joined with "vm-agent".
func DefaultBaseDir() string { return filepath.Join(os.TempDir(), "vm-agent") }

// Parse parses args (without the program name).
func Parse(args []string, output io.Writer) (*Config, error) {
	base := DefaultBaseDir()
	cfg := &Config{}
	fs := flag.NewFlagSet("vm-agent", flag.ContinueOnError)
	fs.SetOutput(output)
	auditMax := byteSize(100 << 20)
	recordQuota := byteSize(2 << 30)
	var roots string
	fs.StringVar(&cfg.Listen, "listen", "0.0.0.0:7070", "listen address")
	var allowedHosts string
	fs.StringVar(&allowedHosts, "allowed-hosts", "", "comma-separated host names callers may use besides addresses, localhost and this machine's name")
	fs.StringVar(&cfg.AuthTokenFile, "auth-token-file", "", "file holding the access token every request must carry; empty means no authentication")
	fs.StringVar(&cfg.AuditLog, "audit-log", filepath.Join(base, "audit", "audit.jsonl"), "audit JSONL path")
	fs.Var(&auditMax, "audit-max-size", "rotate the audit file at this size (e.g. 100MiB)")
	fs.IntVar(&cfg.AuditMaxFiles, "audit-max-files", 10, "number of audit files to keep")
	fs.BoolVar(&cfg.AuditVerbose, "audit-verbose", false, "audit full argv and typed text (troubleshooting only)")
	fs.BoolVar(&cfg.Supervise, "supervise", false, "supervisor mode: restart the agent child process (Windows)")
	fs.StringVar(&cfg.ExecAllowlist, "exec-allowlist-file", "", "optional command allowlist file, one name or absolute path per line")
	fs.StringVar(&cfg.ExecDenylist, "exec-denylist-file", "", "optional command denylist file, same format; checked before the allowlist")
	fs.DurationVar(&cfg.DedupWindow, "dedup-window", 60*time.Second, "request_id deduplication window, 0 disables")
	fs.IntVar(&cfg.MaxConcurrency, "max-concurrency", 32, "global in-flight request limit")
	fs.StringVar(&roots, "root", "", "optional comma-separated directories file operations are limited to")
	fs.StringVar(&cfg.FFmpeg, "ffmpeg", "", "ffmpeg executable; empty searches PATH")
	fs.StringVar(&cfg.RecordDir, "record-dir", filepath.Join(base, "records"), "recording directory")
	fs.Var(&recordQuota, "record-quota", "total size limit of the recording directory (e.g. 2GiB)")
	fs.DurationVar(&cfg.RecordRetention, "record-retention", 24*time.Hour, "retention of finished recordings")
	fs.StringVar(&cfg.JobDir, "job-dir", filepath.Join(base, "jobs"), "background command output directory")
	fs.DurationVar(&cfg.JobRetention, "job-retention", 24*time.Hour, "retention of finished background jobs")
	fs.StringVar(&cfg.UploadS3Endpoint, "upload-s3-endpoint", "", "optional S3-compatible endpoint (host[:port]) for record uploads")
	fs.StringVar(&cfg.UploadS3Bucket, "upload-s3-bucket", "", "bucket for record uploads")
	fs.StringVar(&cfg.UploadS3Prefix, "upload-s3-prefix", "", "object key prefix for record uploads")
	fs.StringVar(&cfg.UploadS3AccessKeyFile, "upload-s3-access-key-file", "", "file holding the S3 access key, reread on every upload")
	fs.StringVar(&cfg.UploadS3SecretKeyFile, "upload-s3-secret-key-file", "", "file holding the S3 secret key, reread on every upload")
	fs.BoolVar(&cfg.UploadS3Insecure, "upload-s3-insecure", false, "use plain HTTP for the S3 endpoint")
	fs.BoolVar(&cfg.Remote, "remote", false, "enable the web remote desktop at /remote/")
	fs.IntVar(&cfg.RemoteUDPPort, "remote-udp-port", 7071, "UDP port carrying the remote desktop's video and input")
	fs.IntVar(&cfg.RemoteTCPPort, "remote-tcp-port", 0, "TCP port carrying the same for viewers that UDP does not reach, 0 for none")
	fs.DurationVar(&cfg.RemoteIdleRelease, "remote-idle-release", 10*time.Minute, "release the remote desktop after this long without input or foreground viewing, 0 never")
	fs.BoolVar(&cfg.RemoteNativeCapture, "remote-native-capture", true, "capture the remote desktop in this process and use ffmpeg only to encode; =false has ffmpeg capture as well")
	fs.BoolVar(&cfg.DesktopService, "desktop-service", false, "run as the Windows service that gives the remote desktop the lock screen")
	fs.BoolVar(&cfg.DesktopHelper, "desktop-helper", false, "run as the secure desktop helper (started by -desktop-service)")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if fs.NArg() > 0 {
		return nil, fmt.Errorf("unexpected arguments: %q", fs.Args())
	}
	cfg.AuditMaxSize = int64(auditMax)
	for _, h := range strings.Split(allowedHosts, ",") {
		if h = strings.TrimSpace(h); h != "" {
			cfg.AllowedHosts = append(cfg.AllowedHosts, h)
		}
	}
	cfg.RecordQuota = int64(recordQuota)
	for _, root := range strings.Split(roots, ",") {
		if root = strings.TrimSpace(root); root != "" {
			if !filepath.IsAbs(root) {
				return nil, fmt.Errorf("-root %q must be an absolute path", root)
			}
			cfg.Roots = append(cfg.Roots, filepath.Clean(root))
		}
	}
	switch {
	case cfg.AuditMaxSize <= 0:
		return nil, errors.New("-audit-max-size must be positive")
	case cfg.AuditMaxFiles < 1:
		return nil, errors.New("-audit-max-files must be at least 1")
	case cfg.DedupWindow < 0:
		return nil, errors.New("-dedup-window must not be negative")
	case cfg.MaxConcurrency < 1:
		return nil, errors.New("-max-concurrency must be at least 1")
	case cfg.RecordQuota <= 0:
		return nil, errors.New("-record-quota must be positive")
	case cfg.RecordRetention <= 0 || cfg.JobRetention <= 0:
		return nil, errors.New("retention durations must be positive")
	case cfg.RemoteUDPPort < 1 || cfg.RemoteUDPPort > 65535:
		return nil, errors.New("-remote-udp-port must be 1 to 65535")
	case cfg.RemoteTCPPort < 0 || cfg.RemoteTCPPort > 65535:
		return nil, errors.New("-remote-tcp-port must be 0 to 65535")
	case cfg.RemoteIdleRelease < 0:
		return nil, errors.New("-remote-idle-release must not be negative")
	}
	return cfg, nil
}

// ChildArgs returns args with every -supervise flag removed, for the child
// started by supervisor mode (spec section 4.1).
func ChildArgs(args []string) []string {
	out := make([]string, 0, len(args))
	for _, arg := range args {
		name := strings.TrimLeft(arg, "-")
		if strings.HasPrefix(arg, "-") && (name == "supervise" || strings.HasPrefix(name, "supervise=")) {
			continue
		}
		out = append(out, arg)
	}
	return out
}

// byteSize is a flag value accepting plain bytes or a KiB/MiB/GiB suffix.
type byteSize int64

func (b *byteSize) String() string { return strconv.FormatInt(int64(*b), 10) }

func (b *byteSize) Set(value string) error {
	n, err := ParseSize(value)
	if err != nil {
		return err
	}
	*b = byteSize(n)
	return nil
}

// ParseSize parses "1048576", "512KiB", "100MiB" or "2GiB".
func ParseSize(value string) (int64, error) {
	value = strings.TrimSpace(value)
	multiplier := int64(1)
	for _, unit := range []struct {
		suffix string
		factor int64
	}{{"KiB", 1 << 10}, {"MiB", 1 << 20}, {"GiB", 1 << 30}, {"B", 1}} {
		if strings.HasSuffix(value, unit.suffix) {
			value, multiplier = strings.TrimSpace(strings.TrimSuffix(value, unit.suffix)), unit.factor
			break
		}
	}
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil || n < 0 || n > (1<<62)/multiplier {
		return 0, fmt.Errorf("invalid size %q", value)
	}
	return n * multiplier, nil
}
