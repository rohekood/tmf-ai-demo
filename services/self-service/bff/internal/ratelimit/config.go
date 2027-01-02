package ratelimit

import (
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/netip"
	"strconv"
	"strings"
)

// Config is the BFF's rate limiting configuration.
type Config struct {
	// Enabled turns every limit off when false (RATE_LIMIT_ENABLED).
	Enabled bool
	// User limits an authenticated caller's /api requests, keyed by the token's sub.
	User Limit
	// IP limits /api requests without a valid identity (the public qualification
	// routes), keyed by client address.
	IP Limit
	// PreAuth is a coarse per-address ceiling on every /api request, counted before
	// the token is checked, so failed authentication cannot be sent unlimited.
	PreAuth Limit
	// WSConnect limits websocket connects, per client address and per user.
	WSConnect Limit
	// WSMessage limits the data frames a connected websocket client sends, per connection.
	WSMessage Limit
	// MaxKeys bounds the buckets each store keeps.
	MaxKeys int
	// TrustedProxies are the peers whose X-Forwarded-For is believed.
	TrustedProxies []netip.Prefix
}

// Defaults are the production defaults: generous for a person using the shop
// (the UI makes a handful of calls per page), tight for a script.
func Defaults() Config {
	return Config{
		Enabled:   true,
		User:      Limit{Rate: 20, Burst: 60},
		IP:        Limit{Rate: 5, Burst: 20},
		PreAuth:   Limit{Rate: 100, Burst: 300},
		WSConnect: Limit{Rate: 0.5, Burst: 10},
		WSMessage: Limit{Rate: 10, Burst: 20},
		MaxKeys:   50000,
	}
}

// ParseEnv reads the RATE_LIMIT_* variables over Defaults and validates them,
// returning every problem found.
func ParseEnv(lookup func(string) (string, bool)) (Config, error) {
	cfg := Defaults()
	var errs []error
	get := func(name string) (string, bool) {
		v, ok := lookup(name)
		v = strings.TrimSpace(v)
		return v, ok && v != "" // empty (e.g. compose passing ${X:-}) means the default
	}
	if v, ok := get("RATE_LIMIT_ENABLED"); ok {
		b, err := strconv.ParseBool(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("RATE_LIMIT_ENABLED %q is not a boolean (use true or false)", v))
		}
		cfg.Enabled = b
	}
	limits := []struct {
		name string
		l    *Limit
	}{{"USER", &cfg.User}, {"IP", &cfg.IP}, {"PREAUTH", &cfg.PreAuth}, {"WS_CONNECT", &cfg.WSConnect}, {"WS_MESSAGE", &cfg.WSMessage}}
	for _, lim := range limits {
		if v, ok := get("RATE_LIMIT_" + lim.name + "_RPS"); ok {
			r, err := strconv.ParseFloat(v, 64)
			if err != nil || r <= 0 || math.IsInf(r, 0) || math.IsNaN(r) {
				errs = append(errs, fmt.Errorf("RATE_LIMIT_%s_RPS %q must be a positive number", lim.name, v))
			} else {
				lim.l.Rate = r
			}
		}
		if v, ok := get("RATE_LIMIT_" + lim.name + "_BURST"); ok {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				errs = append(errs, fmt.Errorf("RATE_LIMIT_%s_BURST %q must be an integer >= 1", lim.name, v))
			} else {
				lim.l.Burst = n
			}
		}
	}
	if v, ok := get("RATE_LIMIT_MAX_KEYS"); ok {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			errs = append(errs, fmt.Errorf("RATE_LIMIT_MAX_KEYS %q must be an integer >= 1", v))
		} else {
			cfg.MaxKeys = n
		}
	}
	if v, ok := get("RATE_LIMIT_TRUSTED_PROXIES"); ok {
		for _, item := range strings.Split(v, ",") {
			if item = strings.TrimSpace(item); item == "" {
				continue
			}
			p, err := parsePrefix(item)
			if err != nil {
				errs = append(errs, fmt.Errorf("RATE_LIMIT_TRUSTED_PROXIES entry %q is not an IP address or CIDR", item))
				continue
			}
			cfg.TrustedProxies = append(cfg.TrustedProxies, p)
		}
	}
	return cfg, errors.Join(errs...)
}

func parsePrefix(s string) (netip.Prefix, error) {
	if strings.Contains(s, "/") {
		return netip.ParsePrefix(s)
	}
	a, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Prefix{}, err
	}
	return netip.PrefixFrom(a, a.BitLen()), nil
}

// LogTrustedProxies logs the trusted proxy ranges at startup so an operator can
// compare them with the proxy that fronts the BFF. With limiting on and none
// configured it warns: every request is then keyed by the TCP peer, so behind
// nginx all clients share the proxy's address and one noisy client exhausts the
// per-address buckets (preauth, ip) for everyone.
func (c Config) LogTrustedProxies(log *slog.Logger) {
	if !c.Enabled {
		return
	}
	if len(c.TrustedProxies) == 0 {
		log.Warn("rate limiting: RATE_LIMIT_TRUSTED_PROXIES is empty; every request is keyed by its TCP peer, " +
			"so behind a proxy all clients share one per-address bucket (set it to match the fronting proxy)")
		return
	}
	ranges := make([]string, len(c.TrustedProxies))
	for i, p := range c.TrustedProxies {
		ranges[i] = p.String()
	}
	log.Info("rate limiting: trusted proxies (must match the fronting proxy or ingress)", "trusted_proxy_ranges", ranges)
}
