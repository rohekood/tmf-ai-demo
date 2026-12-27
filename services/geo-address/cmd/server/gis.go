package main

import (
	"fmt"
	"log/slog"
	"strconv"
	"strings"
)

// gisStandIn is the GEO_GIS_PROVIDER value of the stand-in adapter (internal/adapter/gis).
const gisStandIn = "standin"

// checkGISProvider validates the choice of the GIS adapter, so a bad choice stops the start before
// anything is opened. GEO_GIS_PROVIDER names the adapter; unset it is "standin", the footprint
// rules and gazetteer table answering as the GIS (a test double, for tests and staging). It is the
// only adapter until a real provider's is written (docs/interfaces/external/gis.md), so any other
// value is refused. A production deployment must not run the stand-in without anyone noticing:
// with APP_ENV=production (or "prod", as the self-service BFF also reads it) the start is refused unless GEO_GIS_ALLOW_STANDIN=true says it is
// intended (a pilot on the table data), and then a warning is logged.
func checkGISProvider(getEnv func(string) string) error {
	provider := strings.ToLower(strings.TrimSpace(getEnv("GEO_GIS_PROVIDER")))
	if provider == "" {
		provider = gisStandIn
	}
	if provider != gisStandIn {
		return fmt.Errorf("GEO_GIS_PROVIDER %q is unknown: the only provider is %q", provider, gisStandIn)
	}
	if !isProduction(getEnv("APP_ENV")) {
		return nil
	}
	allowed := false
	if v := getEnv("GEO_GIS_ALLOW_STANDIN"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("GEO_GIS_ALLOW_STANDIN must be true or false, got %q", v)
		}
		allowed = b
	}
	if !allowed {
		return fmt.Errorf("GEO_GIS_PROVIDER %q is the stand-in GIS, a test double: refused with APP_ENV=production "+
			"(configure a real provider, or set GEO_GIS_ALLOW_STANDIN=true to run it knowingly)", provider)
	}
	slog.Warn("running the stand-in GIS in production: coverage comes from the gazetteer table, not a GIS", "provider", provider)
	return nil
}

// isProduction mirrors the self-service BFF's reading of APP_ENV (services/self-service/bff/internal/config):
// "production" and "prod", case-insensitive. Each service is a module of its own and no shared
// package holds the notion, so it is repeated here rather than a module dependency added.
func isProduction(env string) bool {
	switch strings.ToLower(strings.TrimSpace(env)) {
	case "production", "prod":
		return true
	}
	return false
}
