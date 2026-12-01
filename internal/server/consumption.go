package server

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/vector76/cc_usage_dashboard/internal/consumption"
	"github.com/vector76/cc_usage_dashboard/internal/respcache"
)

// handleConsumption processes GET /consumption?period=24h requests.
func (s *Server) handleConsumption(w http.ResponseWriter, r *http.Request) {
	period := r.URL.Query().Get("period")
	if period == "" {
		period = "24h"
	}

	calculate := func() ([]byte, error) {
		result, err := consumption.NewCalculator(s.store.DB()).Calculate(period)
		if err != nil {
			return nil, err
		}
		return json.Marshal(result)
	}
	var body []byte
	var err error
	if s.consumptionCache != nil {
		body, err = s.consumptionCache.Get(period, calculate)
	} else {
		body, err = calculate()
	}
	if err != nil {
		// We log the period (so debugging stays possible) but never echo
		// it in the response body — the dashboard renders d.period via
		// textContent regardless, but the layered defence is cheap. A
		// malformed ?period is the caller's error, so it answers 400 like
		// /api/usage/breakdown; anything else is a query failure.
		if errors.Is(err, consumption.ErrInvalidPeriod) {
			slog.Warn("consumption: bad period", "err", err, "period", period)
			writeJSONError(w, http.StatusBadRequest, "invalid period")
			return
		}
		slog.Error("consumption calculation failed", "err", err, "period", period)
		writeJSONError(w, http.StatusInternalServerError, "calculation error")
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	w.Write(body)
}

// EnableResponseCache turns on stale-while-revalidate caching for the two
// endpoints the dashboard polls (/api/dashboard/state and /consumption; see
// internal/respcache). Off by default so tests that write and then query see
// live data; cmd/trayapp enables it. Safe to call once before serving
// traffic; concurrent calls are not supported.
func (s *Server) EnableResponseCache() {
	s.consumptionCache = respcache.New(respcache.Options{})
	if s.dashboardHandler != nil {
		s.dashboardHandler.SetCache(respcache.New(respcache.Options{}))
	}
}
