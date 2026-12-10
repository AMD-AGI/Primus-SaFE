/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package api

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"k8s.io/klog/v2"
)

// prometheusPaths are the read paths of the Prometheus API served under /prometheus. Every other
// path, writes and admin among them, is not a route.
var prometheusPaths = []string{
	"/api/v1/query",
	"/api/v1/query_range",
	"/api/v1/series",
	"/api/v1/labels",
	"/api/v1/label/{name}/values",
}

var labelNameRE = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// forwardedRequestHeaders are the request headers VictoriaMetrics gets; credentials stay here.
var forwardedRequestHeaders = []string{"Accept", "Accept-Encoding", "Content-Type"}

// hopByHop are the response headers not copied back.
var hopByHop = map[string]bool{
	"Connection": true, "Keep-Alive": true, "Proxy-Authenticate": true, "Proxy-Authorization": true,
	"Te": true, "Trailer": true, "Transfer-Encoding": true, "Upgrade": true,
}

// handlePrometheus forwards a Prometheus API read to VictoriaMetrics and answers what it answers.
// Only a VictoriaMetrics that cannot be reached gets the error body of this service.
func (a *API) handlePrometheus(w http.ResponseWriter, r *http.Request) {
	upstream := strings.TrimPrefix(r.URL.Path, Prefix+"/prometheus")
	if r.Pattern != "" && strings.HasSuffix(r.Pattern, "/label/{name}/values") {
		name := r.PathValue("name")
		if !labelNameRE.MatchString(name) {
			a.writeError(w, r, invalidArgument("%q is not a label name", name))
			return
		}
		upstream = "/api/v1/label/" + url.PathEscape(name) + "/values"
	}
	header := http.Header{}
	for _, h := range forwardedRequestHeaders {
		if v := r.Header.Values(h); len(v) > 0 {
			header[h] = v
		}
	}
	var body io.Reader
	if r.Method == http.MethodPost {
		body = http.MaxBytesReader(w, r.Body, a.cfg.MaxBodyBytes)
		if header.Get("Content-Type") == "" {
			header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
	}
	resp, err := a.stores.VM.Forward(r.Context(), r.Method, upstream, r.URL.RawQuery, header, body)
	if err != nil {
		// The body was cut while it was sent, which is the request's fault, not VictoriaMetrics'.
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			err = invalidArgument("the body is larger than %d bytes", tooLarge.Limit)
		}
		a.writeError(w, r, err)
		return
	}
	defer resp.Body.Close()
	for k, vs := range resp.Header {
		if hopByHop[http.CanonicalHeaderKey(k)] {
			continue
		}
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	if _, err := io.Copy(w, resp.Body); err != nil {
		klog.V(2).Infof("copy the VictoriaMetrics answer to %s: %v", r.URL.Path, err)
	}
}
