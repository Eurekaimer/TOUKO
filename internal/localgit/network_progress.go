package localgit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

// Progress contains only recognized Git phases and counts, never raw Git output
// or credentials. A missing total means that Git cannot yet estimate progress.
type Progress struct {
	Phase       string `json:"phase"`
	Current     int    `json:"current,omitempty"`
	Total       int    `json:"total,omitempty"`
	Attempt     int    `json:"attempt,omitempty"`
	MaxAttempts int    `json:"max_attempts,omitempty"`
}

type progressKey struct{}
type networkKey struct{}
type proxyKey struct{}

type networkProxy struct {
	variable string
	value    string
}

// WithProgress connects one operation to its own progress consumer.
func WithProgress(ctx context.Context, report func(Progress)) context.Context {
	return context.WithValue(ctx, progressKey{}, report)
}

// ReportProgress reports a known operation phase when a consumer is present.
func ReportProgress(ctx context.Context, progress Progress) {
	if report, ok := ctx.Value(progressKey{}).(func(Progress)); ok && report != nil {
		report(progress)
	}
}

// withNetworkProxy imports only the user's matching global http.proxy value.
// Other global Git configuration remains disabled. Existing proxy environment
// variables take precedence, and authenticated proxy URLs are not copied into
// a child process environment.
func withNetworkProxy(ctx context.Context, remote string) (context.Context, error) {
	if _, ok := ctx.Value(proxyKey{}).(networkProxy); ok {
		return ctx, nil
	}
	// An empty result also avoids repeating git config during the same push.
	markChecked := func(ctx context.Context) (context.Context, error) {
		return context.WithValue(ctx, proxyKey{}, networkProxy{}), nil
	}
	u, err := url.Parse(remote)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return markChecked(ctx)
	}
	for _, name := range []string{u.Scheme + "_proxy", strings.ToUpper(u.Scheme) + "_PROXY", "all_proxy", "ALL_PROXY"} {
		if os.Getenv(name) != "" {
			return markChecked(ctx)
		}
	}
	cmd := exec.CommandContext(ctx, "git", "config", "--global", "--get-urlmatch", "http.proxy", remote)
	for _, item := range gitEnvironment() {
		if !strings.HasPrefix(item, "GIT_CONFIG_GLOBAL=") {
			cmd.Env = append(cmd.Env, item)
		}
	}
	var out cappedOutput
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx, ctx.Err()
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return markChecked(ctx)
		}
		return ctx, fmt.Errorf("read Git proxy configuration: %w", err)
	}
	value := strings.TrimSpace(out.String())
	if value == "" {
		return markChecked(ctx)
	}
	if !strings.Contains(value, "://") {
		value = "http://" + value
	}
	proxy, err := url.Parse(value)
	if err != nil || proxy.Hostname() == "" || strings.ContainsAny(value, "\r\n\x00") {
		return ctx, errors.New("invalid Git proxy configuration")
	}
	switch proxy.Scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return ctx, errors.New("unsupported Git proxy scheme")
	}
	if proxy.User != nil {
		return ctx, errors.New("authenticated Git proxy must be supplied through the process proxy environment")
	}
	return context.WithValue(ctx, proxyKey{}, networkProxy{variable: u.Scheme + "_proxy", value: value}), nil
}

const networkIdleSeconds = 30
const networkAttempts = 3

// runNetwork retries only Git's low-speed timeout. Authentication, permission,
// and ordinary Git errors are returned immediately. Git must have cleaned up a
// failed clone before another attempt; unknown files are never removed here.
func runNetwork(ctx context.Context, dir, token string, clone bool, idleSeconds, attempts int, args ...string) (string, error) {
	ctx = context.WithValue(ctx, networkKey{}, true)
	networkArgs := make([]string, 0, len(args)+4)
	networkArgs = append(networkArgs, "-c", "http.lowSpeedLimit=1", "-c", "http.lowSpeedTime="+strconv.Itoa(idleSeconds))
	networkArgs = append(networkArgs, args...)
	for attempt := 1; attempt <= attempts; attempt++ {
		ReportProgress(ctx, Progress{Phase: "network-attempt", Attempt: attempt, MaxAttempts: attempts})
		stderr, err := runCredentialed(ctx, dir, token, networkArgs...)
		if err == nil || ctx.Err() != nil || !strings.Contains(stderr, "Operation too slow") {
			return stderr, err
		}
		if attempt == attempts {
			return stderr, fmt.Errorf("no transfer for %d seconds; all %d attempts failed: %w", idleSeconds, attempts, err)
		}
		if clone {
			entries, readErr := os.ReadDir(dir)
			if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
				return stderr, readErr
			}
			if len(entries) != 0 {
				return stderr, errors.New("Git left files in the clone directory; automatic retry stopped without removing them")
			}
		}
		ReportProgress(ctx, Progress{Phase: "retry", Attempt: attempt + 1, MaxAttempts: attempts})
	}
	return "", errors.New("no network attempts configured")
}

// gitProgressWriter translates only known progress lines; arbitrary remote
// output is never forwarded to the UI. Git separates updates with CR or LF.
type gitProgressWriter struct {
	ctx      context.Context
	line     []byte
	overflow bool
	timedOut bool
}

func (w *gitProgressWriter) Write(data []byte) (int, error) {
	for _, b := range data {
		if b == '\r' || b == '\n' {
			if !w.overflow {
				w.reportLine()
			}
			w.line = w.line[:0]
			w.overflow = false
		} else if len(w.line) < 4096 {
			w.line = append(w.line, b)
		} else {
			w.overflow = true
		}
	}
	return len(data), nil
}

func (w *gitProgressWriter) reportLine() {
	line := strings.TrimSpace(string(w.line))
	if strings.Contains(line, "Operation too slow") {
		w.timedOut = true
	}
	line = strings.TrimPrefix(line, "remote: ")
	label, rest, ok := strings.Cut(line, ":")
	if !ok {
		return
	}
	phase := ""
	switch label {
	case "Counting objects":
		phase = "counting"
	case "Compressing objects":
		phase = "compressing"
	case "Receiving objects":
		phase = "receiving"
	case "Resolving deltas":
		phase = "resolving"
	case "Updating files":
		phase = "checkout"
	default:
		return
	}
	left := strings.IndexByte(rest, '(')
	right := strings.IndexByte(rest, ')')
	if left < 0 || right <= left {
		return
	}
	current, total, ok := strings.Cut(rest[left+1:right], "/")
	if !ok {
		return
	}
	n, err1 := strconv.Atoi(strings.TrimSpace(current))
	d, err2 := strconv.Atoi(strings.TrimSpace(total))
	if err1 != nil || err2 != nil || d <= 0 || n < 0 || n > d {
		return
	}
	ReportProgress(w.ctx, Progress{Phase: phase, Current: n, Total: d})
}

var _ io.Writer = (*gitProgressWriter)(nil)
