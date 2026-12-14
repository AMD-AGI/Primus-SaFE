/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package api

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Page sizes of the list routes.
const (
	DefaultLimit = 100
	MaxLimit     = 500
)

// parseLimit reads limit: DefaultLimit when absent, at most MaxLimit.
func parseLimit(q url.Values) (int, error) {
	s := q.Get("limit")
	if s == "" {
		return DefaultLimit, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 {
		return 0, invalidArgument("limit %q is not a positive integer", s)
	}
	return min(n, MaxLimit), nil
}

// parseTime reads an RFC 3339 time; absent is the zero time.
func parseTime(q url.Values, name string) (time.Time, error) {
	s := q.Get(name)
	if s == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, invalidArgument("%s %q is not an RFC 3339 time", name, s)
	}
	return t.UTC(), nil
}

// parseRange reads start and end, either of which may be absent.
func parseRange(q url.Values) (start, end time.Time, err error) {
	if start, err = parseTime(q, "start"); err != nil {
		return
	}
	if end, err = parseTime(q, "end"); err != nil {
		return
	}
	if !start.IsZero() && !end.IsZero() && end.Before(start) {
		err = invalidArgument("end %s is before start %s", q.Get("end"), q.Get("start"))
	}
	return
}

// cursor is the position after the last item of a page. It goes out base64-encoded and is opaque
// to clients; T is written with full precision so the keyset comparison is exact.
type cursor struct {
	T  time.Time `json:"t"`
	ID string    `json:"id"`
}

func (c cursor) encode() string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

func parseCursor(q url.Values) (*cursor, error) {
	s := q.Get("continue")
	if s == "" {
		return nil, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(s)
	var c cursor
	if err == nil {
		err = json.Unmarshal(b, &c)
	}
	if err != nil || c.T.IsZero() || c.ID == "" {
		return nil, invalidArgument("continue is not a token this server returned")
	}
	return &c, nil
}

// decodeBody reads a JSON request body of at most MaxBodyBytes.
func (a *API) decodeBody(w http.ResponseWriter, r *http.Request, v any) error {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, a.cfg.MaxBodyBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return invalidArgument("request body is larger than %d bytes", tooLarge.Limit)
		}
		return invalidArgument("read request body: %v", err)
	}
	if err := json.Unmarshal(body, v); err != nil {
		return invalidArgument("request body is not valid JSON: %v", err)
	}
	return nil
}

var promDurationRE = regexp.MustCompile(`^(?:(\d+(?:\.\d+)?)(ms|s|m|h|d|w|y))+$`)
var promDurationPartRE = regexp.MustCompile(`(\d+(?:\.\d+)?)(ms|s|m|h|d|w|y)`)

var promDurationUnits = map[string]time.Duration{
	"ms": time.Millisecond,
	"s":  time.Second,
	"m":  time.Minute,
	"h":  time.Hour,
	"d":  24 * time.Hour,
	"w":  7 * 24 * time.Hour,
	"y":  365 * 24 * time.Hour,
}

// ParseDuration reads a PromQL duration ("90s", "1h30m", "7d") or a number of seconds.
func ParseDuration(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if f, err := strconv.ParseFloat(s, 64); err == nil && f >= 0 && !math.IsInf(f, 0) {
		return time.Duration(f * float64(time.Second)), nil
	}
	if !promDurationRE.MatchString(s) {
		return 0, fmt.Errorf("cannot parse %q as a duration", s)
	}
	var d time.Duration
	for _, part := range promDurationPartRE.FindAllStringSubmatch(s, -1) {
		n, _ := strconv.ParseFloat(part[1], 64)
		d += time.Duration(n * float64(promDurationUnits[part[2]]))
	}
	return d, nil
}

// FormatDuration writes d in whole days when it is, as retention is configured.
func FormatDuration(d time.Duration) string {
	if d == 0 {
		return ""
	}
	if d%(24*time.Hour) == 0 {
		return strconv.FormatInt(int64(d/(24*time.Hour)), 10) + "d"
	}
	return d.String()
}
