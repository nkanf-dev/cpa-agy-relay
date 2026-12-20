package agy

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/longafterx/cpa-agy-relay/internal/process"
)

// Both CLI quota commands return the same report with per-model-group buckets.

type agyLimitBucket struct {
	ID                string   `json:"id"`
	Name              string   `json:"name"`
	Description       string   `json:"description"`
	Window            string   `json:"window"`
	Disabled          bool     `json:"disabled"`
	RemainingFraction *float64 `json:"remaining_fraction"`
	ResetTime         string   `json:"reset_time"`
}

type LimitGroup struct {
	Name        string           `json:"name"`
	Description string           `json:"description"`
	Buckets     []agyLimitBucket `json:"buckets"`
}

type Limits struct {
	Description string       `json:"description"`
	Groups      []LimitGroup `json:"groups"`
}

type agyUsageCommandOutput struct {
	Status  string `json:"status"`
	Error   string `json:"error"`
	Command *struct {
		Name string `json:"name"`
		Data Limits `json:"data"`
	} `json:"command"`
}

// exhausted reports whether an enabled bucket has no quota left and has not reset yet.
func (b agyLimitBucket) exhausted(now time.Time) bool {
	if b.Disabled || b.RemainingFraction == nil || *b.RemainingFraction > 0 {
		return false
	}
	if reset, ok := b.resetAt(); ok && !reset.After(now) {
		return false
	}
	return true
}

func (b agyLimitBucket) resetAt() (time.Time, bool) {
	if strings.TrimSpace(b.ResetTime) == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, b.ResetTime)
	return t, err == nil
}

// groupModelSlugs returns slugified model names from "Models within this group: A, B, C".
func (g LimitGroup) groupModelSlugs() []string {
	desc := g.Description
	if idx := strings.IndexByte(desc, ':'); idx >= 0 {
		desc = desc[idx+1:]
	}
	var slugs []string
	for _, name := range strings.Split(desc, ",") {
		if slug := slugifyModelLabel(stripEffortLabel(name)); slug != "" {
			slugs = append(slugs, slug)
		}
	}
	return slugs
}

// groupForModel finds the limit group whose model list matches the native agy model,
// e.g. "claude-opus-4-6-thinking" belongs to the group listing "Claude Opus 4.6".
func (l *Limits) groupForModel(nativeModel string) *LimitGroup {
	if l == nil {
		return nil
	}
	slug := slugifyModelLabel(nativeModel)
	if slug == "" {
		return nil
	}
	var best *LimitGroup
	bestLen := 0
	for i := range l.Groups {
		for _, candidate := range l.Groups[i].groupModelSlugs() {
			if (slug == candidate || strings.HasPrefix(slug, candidate+"-")) && len(candidate) > bestLen {
				best = &l.Groups[i]
				bestLen = len(candidate)
			}
		}
	}
	return best
}

func parseAgyUsageOutput(raw []byte) (Limits, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return Limits{}, fmt.Errorf("empty stdout")
	}
	var out agyUsageCommandOutput
	if err := json.Unmarshal(trimmed, &out); err != nil {
		// Fall back to the last JSON line if agy printed anything before the result.
		lines := bytes.Split(trimmed, []byte("\n"))
		if errLine := json.Unmarshal(bytes.TrimSpace(lines[len(lines)-1]), &out); errLine != nil {
			return Limits{}, fmt.Errorf("decode usage output: %w", err)
		}
	}
	if !strings.EqualFold(out.Status, "SUCCESS") {
		return Limits{}, fmt.Errorf("usage command ended with status %q: %s", out.Status, out.Error)
	}
	if out.Command == nil || out.Command.Name != "usage" {
		return Limits{}, fmt.Errorf("agy returned a response without a usage command report")
	}
	if len(out.Command.Data.Groups) == 0 {
		return Limits{}, fmt.Errorf("usage command returned no limit groups")
	}
	return out.Command.Data, nil
}

func fetchAgyLimits(cfg Config) (Limits, error) {
	if err := ValidateBinaryPath(cfg.BinaryPath); err != nil {
		return Limits{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	releaseSlot, err := acquireAGYSlot(ctx, cfg, singleProcessLimitsWait)
	if err != nil {
		return Limits{}, err
	}
	defer releaseSlot()
	if cfg.SingleProcess {
		evictResidentsAndWait("", errors.New("single_process mode switching to quota check"))
	}
	cfg.BinaryPath = ResolveBinaryPath(cfg.BinaryPath)
	version, err := runQuotaCommand(ctx, cfg, "--version")
	if err != nil {
		return Limits{}, err
	}
	args, err := quotaCommandArgs(string(version))
	if err != nil {
		return Limits{}, err
	}
	raw, err := runQuotaCommand(ctx, cfg, args...)
	if err != nil {
		return Limits{}, err
	}
	return parseAgyUsageOutput(raw)
}

// Choose the built-in command before running it. Older CLIs can interpret unknown commands as prompts.
func quotaCommandArgs(version string) ([]string, error) {
	version = strings.TrimSpace(version)
	parts := strings.Split(strings.TrimPrefix(version, "v"), ".")
	var release [3]uint64
	if len(parts) != len(release) {
		return nil, fmt.Errorf("unrecognized agy release %q for quota tracking", version)
	}
	for i, part := range parts {
		n, err := strconv.ParseUint(part, 10, 32)
		if err != nil {
			return nil, fmt.Errorf("unrecognized agy release %q for quota tracking", version)
		}
		release[i] = n
	}
	switch {
	case slices.Compare(release[:], []uint64{1, 5, 22}) >= 0:
		return []string{"usage", "--json"}, nil
	case slices.Compare(release[:], []uint64{1, 1, 11}) >= 0:
		// The CLI handles this fixed slash command without starting a model turn.
		return []string{"-p", "/usage", "--output-format", "json"}, nil
	default:
		return nil, fmt.Errorf("quota tracking requires agy 1.1.11 or later (installed %s)", version)
	}
}

func runQuotaCommand(ctx context.Context, cfg Config, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, cfg.BinaryPath, args...)
	if cfg.Workdir != "" {
		cmd.Dir = cfg.Workdir
	}
	applyAccountEnv(cmd, cfg)
	process.ConfigureGroup(cmd)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, classifyAgyError(err, stderr.String())
	}
	process.Children.Add(cmd)
	errWait := cmd.Wait()
	process.Children.Remove(cmd)

	if ctx.Err() != nil {
		return nil, classifyAgyError(ctx.Err(), stderr.String())
	}
	if errWait != nil {
		return nil, classifyAgyError(errWait, stderr.String())
	}
	return stdout.Bytes(), nil
}

type limitsSnapshot struct {
	limits    *Limits
	fetchedAt time.Time // Last successful observation, even when the latest attempt failed.
	err       error
}

type limitsRefresh struct {
	done   chan struct{}
	result limitsSnapshot
}

type limitsCache struct {
	sync.Mutex
	binaryPath  string
	current     limitsSnapshot
	nextRefresh time.Time
	pending     *limitsRefresh
}

// limitsState holds one cache per account home ("" is the CLIProxyAPI process HOME).
var limitsState = struct {
	sync.Mutex
	byHome map[string]*limitsCache
}{byHome: map[string]*limitsCache{}}

// fetchLimitsFunc is swapped out in tests.
var fetchLimitsFunc = fetchAgyLimits

func limitsRefreshInterval(cfg Config) time.Duration {
	d, err := time.ParseDuration(cfg.LimitsRefreshInterval)
	if err != nil || d <= 0 {
		return time.Minute
	}
	return d
}

func limitsCacheFor(cfg Config) *limitsCache {
	limitsState.Lock()
	defer limitsState.Unlock()
	c := limitsState.byHome[cfg.AccountHome]
	if c == nil || c.binaryPath != cfg.BinaryPath {
		c = &limitsCache{binaryPath: cfg.BinaryPath}
		limitsState.byHome[cfg.AccountHome] = c
	}
	return c
}

func invalidateLimits() {
	limitsState.Lock()
	limitsState.byHome = map[string]*limitsCache{}
	limitsState.Unlock()
}

// markLimitsStale forces the next lookup to refresh, e.g. after agy reports a quota error.
func markLimitsStale() {
	limitsState.Lock()
	defer limitsState.Unlock()
	for _, c := range limitsState.byHome {
		c.Lock()
		c.nextRefresh = time.Time{}
		c.Unlock()
	}
}

// A report is usable until its first enabled window resets. A successful
// CLI exit alone does not guarantee the quota data is current or complete.
func (l *Limits) nextReset(now time.Time) (time.Time, error) {
	var first time.Time
	for _, group := range l.Groups {
		for _, b := range group.Buckets {
			if b.Disabled {
				continue
			}
			if b.RemainingFraction == nil {
				return time.Time{}, newRetryableError("agy_quota_unavailable", "Antigravity did not report remaining quota", http.StatusBadGateway)
			}
			reset, ok := b.resetAt()
			if !ok {
				continue
			}
			if !reset.After(now) {
				return time.Time{}, newRetryableError("agy_quota_unavailable", "Antigravity returned an expired quota window", http.StatusBadGateway)
			}
			if first.IsZero() || reset.Before(first) {
				first = reset
			}
		}
	}
	return first, nil
}

// Keep valid historical windows on the accounts page. Never mutate a shared report.
func (l *Limits) history(now time.Time) *Limits {
	if l == nil {
		return nil
	}
	out := *l
	out.Groups = slices.Clone(l.Groups)
	for i, group := range out.Groups {
		buckets := slices.Clone(group.Buckets)
		for j, b := range buckets {
			if reset, ok := b.resetAt(); ok && !b.Disabled && !reset.After(now) {
				buckets[j].RemainingFraction = nil
			}
		}
		out.Groups[i].Buckets = buckets
	}
	return &out
}

func (c *limitsCache) store(cfg Config, limits Limits, err error, now time.Time) {
	var reset time.Time
	if err == nil {
		reset, err = limits.nextReset(now)
	}
	c.Lock()
	defer c.Unlock()
	// Throttle passive reads after a failure without moving the success timestamp.
	c.nextRefresh = now.Add(limitsRefreshInterval(cfg))
	c.current.err = err
	if err == nil {
		c.current.limits = &limits
		c.current.fetchedAt = now
		if !reset.IsZero() && reset.Before(c.nextRefresh) {
			c.nextRefresh = reset
		}
	}
	if r := c.pending; r != nil {
		r.result = c.current
		c.pending = nil
		close(r.done)
	}
}

// Every caller for this account joins the same CLI invocation. Only management
// requests wait for it. Generation keeps using the last completed snapshot.
func (c *limitsCache) lookup(cfg Config, force bool) (limitsSnapshot, *limitsRefresh) {
	c.Lock()
	defer c.Unlock()
	if c.pending == nil && (force || !time.Now().Before(c.nextRefresh)) {
		c.pending = &limitsRefresh{done: make(chan struct{})}
		go func() {
			limits, err := fetchLimitsFunc(cfg)
			c.store(cfg, limits, err, time.Now())
		}()
	}
	return c.current, c.pending
}

// CurrentLimits reports the last successful observation and the latest error.
// When a refresh fails, historical values are only suitable for a labelled display.
func CurrentLimits(cfg Config, refresh bool) (*Limits, time.Time, error) {
	snapshot, pending := limitsCacheFor(cfg).lookup(cfg, refresh)
	if pending != nil {
		<-pending.done
		snapshot = pending.result
	}
	if snapshot.err != nil {
		return snapshot.limits.history(time.Now()), snapshot.fetchedAt, snapshot.err
	}
	return snapshot.limits, snapshot.fetchedAt, nil
}

func cachedLimits(cfg Config) limitsSnapshot {
	snapshot, _ := limitsCacheFor(cfg).lookup(cfg, false)
	return snapshot
}

// checkModelLimits rejects a request up front when the model's quota group is known to be exhausted.
func checkModelLimits(cfg Config, nativeModel string) error {
	if !cfg.LimitsTracking || !cfg.EnforceLimits {
		return nil
	}
	group := cachedLimits(cfg).limits.groupForModel(nativeModel)
	if group == nil {
		return nil
	}
	now := time.Now()
	for _, b := range group.Buckets {
		if !b.exhausted(now) {
			continue
		}
		msg := fmt.Sprintf("Antigravity %s limit for %s is exhausted", nonEmpty(b.Window, b.ID), group.Name)
		retryAfter := 0
		if reset, ok := b.resetAt(); ok {
			msg += fmt.Sprintf("; resets at %s (in %s)", reset.UTC().Format(time.RFC3339), reset.Sub(now).Round(time.Minute))
			retryAfter = int(math.Ceil(reset.Sub(now).Seconds()))
		}
		return &Error{Code: "agy_quota_exhausted", Message: msg, HTTPStatus: http.StatusTooManyRequests, Retryable: true, RetryAfterSeconds: retryAfter}
	}
	return nil
}

// limitHeaders describes the quota group of a model as response headers.
func limitHeaders(cfg Config, nativeModel string) http.Header {
	if !cfg.LimitsTracking {
		return nil
	}
	snapshot := cachedLimits(cfg)
	if snapshot.err != nil {
		return nil
	}
	group := snapshot.limits.groupForModel(nativeModel)
	if group == nil {
		return nil
	}
	h := http.Header{}
	h.Set("X-AGY-Limit-Group", group.Name)
	now := time.Now()
	for _, b := range group.Buckets {
		reset, hasReset := b.resetAt()
		if hasReset && !b.Disabled && !reset.After(now) {
			continue
		}
		window := strings.TrimSpace(b.Window)
		if window == "" {
			window = b.ID
		}
		prefix := "X-AGY-Limit-" + http.CanonicalHeaderKey(window)
		switch {
		case b.Disabled:
			h.Set(prefix+"-Remaining", "disabled")
		case b.RemainingFraction != nil:
			h.Set(prefix+"-Remaining", formatPercent(*b.RemainingFraction))
		}
		if hasReset {
			h.Set(prefix+"-Reset", reset.UTC().Format(time.RFC3339))
		}
	}
	return h
}

func formatPercent(fraction float64) string {
	return strconv.FormatFloat(math.Round(fraction*1000)/10, 'f', -1, 64) + "%"
}

func mergeHeaders(dst, src http.Header) {
	for k, values := range src {
		for _, v := range values {
			dst.Add(k, v)
		}
	}
}
