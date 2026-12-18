// Package daemon runs the reviewer-bot backend (GitHub poller, worker loop,
// subprocess runners, interactive question broker, and PostgreSQL history) as a
// detached local service over a Unix domain socket so TUI clients can attach,
// detach, and reconnect without interrupting active reviews.
package daemon

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	// StateDirEnv overrides where daemon sockets, lockfiles, and logs live.
	StateDirEnv = "REVIEWER_BOT_STATE_DIR"

	// maxUnixSocketPath stays safely under macOS's 104-byte sockaddr_un limit.
	maxUnixSocketPath = 100
	hashPrefixBytes   = 6 // 12 hex characters
	daemonIDBytes     = 16
	stateDirPerm      = 0o700
	decimalBase       = 10
)

// Paths holds the local filesystem paths scoped to one database-backed daemon.
type Paths struct {
	StateDir   string
	SocketPath string
	LockPath   string
	LogPath    string
}

// ResolvePaths computes deterministic local socket, lock, and log paths scoped
// to databaseURL so daemons targeting the same PostgreSQL database coordinate
// cleanly while distinct databases stay isolated.
func ResolvePaths(databaseURL string) Paths {
	return PathsInDir(defaultStateDir(), databaseURL)
}

// PathsInDir computes daemon paths inside dir scoped to databaseURL. When the
// resulting Unix socket path would exceed macOS's sockaddr_un limit, the socket
// falls back to a short per-user directory in /tmp.
func PathsInDir(dir, databaseURL string) Paths {
	sum := sha256.Sum256([]byte(strings.TrimSpace(databaseURL)))
	tag := hex.EncodeToString(sum[:hashPrefixBytes])

	sock := filepath.Join(dir, "d-"+tag+".sock")
	if len(sock) > maxUnixSocketPath {
		shortDir := filepath.Join(os.TempDir(), "rb-"+strconv.Itoa(os.Getuid()))
		sock = filepath.Join(shortDir, "d-"+tag+".sock")
	}
	return Paths{
		StateDir:   dir,
		SocketPath: sock,
		LockPath:   filepath.Join(dir, "d-"+tag+".lock"),
		LogPath:    filepath.Join(dir, "d-"+tag+".log"),
	}
}

func defaultStateDir() string {
	if custom := strings.TrimSpace(os.Getenv(StateDirEnv)); custom != "" {
		return custom
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_STATE_HOME")); xdg != "" {
		return filepath.Join(xdg, "reviewer-bot")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(os.TempDir(), "reviewer-bot-"+strconv.Itoa(os.Getuid()))
	}
	return filepath.Join(home, ".local", "state", "reviewer-bot")
}

// AdvisoryLockKey returns a deterministic signed 64-bit PostgreSQL advisory
// lock key derived from databaseURL.
func AdvisoryLockKey(databaseURL string) int64 {
	sum := sha256.Sum256([]byte("reviewer-bot:daemon:" + strings.TrimSpace(databaseURL)))
	// Mask the sign bit so the conversion stays in [0, math.MaxInt64].
	const positiveMask = uint64(1<<63 - 1)
	return int64(binary.BigEndian.Uint64(sum[:8]) & positiveMask)
}

// NewDaemonID returns a fresh random 32-hex-character identifier for one daemon
// process lifetime.
func NewDaemonID() string {
	var raw [daemonIDBytes]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("d-%d-%d", os.Getpid(), time.Now().UnixNano())
	}
	return hex.EncodeToString(raw[:])
}

// ConfigFingerprint holds the daemon-significant settings hashed into a
// ConfigHash so an attaching TUI can spot when a running daemon was started
// with an older .env configuration.
type ConfigFingerprint struct {
	Repos          []string
	PromptFiles    []string
	PollInterval   time.Duration
	MaxConcurrency int
	TaskTimeout    time.Duration
	AgyWeight      int
	ClaudeWeight   int
	CodexWeight    int
}

// Hash computes a stable short hex digest of f.
func (f ConfigFingerprint) Hash() string {
	repos := slices.Clone(f.Repos)
	slices.Sort(repos)

	var b strings.Builder
	b.WriteString("repos=")
	b.WriteString(strings.Join(repos, ","))
	b.WriteString("\nprompts=")
	b.WriteString(strings.Join(f.PromptFiles, ","))
	b.WriteString("\npoll=")
	b.WriteString(strconv.FormatInt(int64(f.PollInterval), decimalBase))
	b.WriteString("\nconc=")
	b.WriteString(strconv.Itoa(f.MaxConcurrency))
	b.WriteString("\ntimeout=")
	b.WriteString(strconv.FormatInt(int64(f.TaskTimeout), decimalBase))
	b.WriteString("\nweights=")
	b.WriteString(strconv.Itoa(f.AgyWeight))
	b.WriteByte(':')
	b.WriteString(strconv.Itoa(f.ClaudeWeight))
	b.WriteByte(':')
	b.WriteString(strconv.Itoa(f.CodexWeight))

	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:hashPrefixBytes])
}
