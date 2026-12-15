/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"
)

// Limits of a POST /logs/search body. dataplane-api searches with one identity for every caller, so the body may
// only read the indices its kind picks, and only as much as these allow.
const (
	// MaxSearchResults bounds from + size, as OpenSearch's default index.max_result_window does.
	MaxSearchResults = 10000
	// MaxSearchAggDepth bounds how deep aggregations nest.
	MaxSearchAggDepth = 3
	// MaxSearchAggSize bounds the buckets one terms aggregation asks for.
	MaxSearchAggSize = 1000
	// maxSearchNesting bounds how deep the body's JSON nests.
	maxSearchNesting = 64
)

// searchTopLevelKeys are the parts of a _search body a log search may send.
var searchTopLevelKeys = map[string]bool{
	"query": true, "sort": true, "size": true, "from": true, "_source": true, "search_after": true,
	"track_total_hits": true, "aggs": true, "aggregations": true, "timeout": true,
}

// searchAggTypes are the aggregations a log search may run: counting and bucketing, nothing that runs a script or
// reads other documents.
var searchAggTypes = map[string]bool{
	"terms": true, "date_histogram": true, "histogram": true, "filter": true, "filters": true, "range": true,
	"date_range": true, "missing": true, "value_count": true, "cardinality": true, "min": true, "max": true,
	"avg": true, "sum": true, "stats": true,
}

// searchForbiddenKeys may appear nowhere in the body: they run scripts, read documents of other indices, or lift the
// bound on what a regular expression may cost. The query types are allowlisted too (searchCompoundQueries,
// searchLeafQueries); this list is the second line, for scripts in sorts and in the parameters of an allowed type.
// Being any key, they cannot be field names either, so a query type is refused by the allowlist, not here: a wrapper
// query, which would hide its query from the check, is a type no allowlist has.
var searchForbiddenKeys = map[string]string{
	"script":                      "scripts are not allowed",
	"script_fields":               "scripts are not allowed",
	"minimum_should_match_script": "scripts are not allowed",
	"runtime_mappings":            "runtime fields are not allowed",
	"more_like_this":              "more_like_this reads other documents",
	"percolate":                   "percolate reads other documents",
	"indexed_shape":               "an indexed shape reads other documents",
	"max_determinized_states":     "the cost bound of a regular expression is not changed",
}

// compoundQuery is what a query type that holds other queries may have: the keys of its inner queries, which are
// checked as queries, and its parameters. Any other key is refused, so an alias OpenSearch also parses as a query
// key (bool's deprecated mustNot) or a key a later version adds is not skipped; so is nested's inner_hits, whose
// sorts and highlights the checks would not see.
type compoundQuery struct {
	queries []string
	params  []string
}

// searchCompoundQueries are the query types that hold other queries, with the keys OpenSearch 2.11 reads for each.
var searchCompoundQueries = map[string]compoundQuery{
	"bool":           {queries: []string{"must", "should", "filter", "must_not"}, params: []string{"minimum_should_match", "adjust_pure_negative"}},
	"constant_score": {queries: []string{"filter"}},
	"dis_max":        {queries: []string{"queries"}, params: []string{"tie_breaker"}},
	"boosting":       {queries: []string{"positive", "negative"}, params: []string{"negative_boost"}},
	"nested":         {queries: []string{"query"}, params: []string{"path", "score_mode", "ignore_unmapped"}},
}

// compoundQueryParams are the parameters every compound query takes.
var compoundQueryParams = []string{"boost", "_name"}

// searchLeafQueries are the other query types a log search may use: matching terms, text, ranges and patterns.
var searchLeafQueries = map[string]bool{
	"term": true, "terms": true, "match": true, "match_phrase": true, "match_phrase_prefix": true, "multi_match": true,
	"range": true, "exists": true, "prefix": true, "wildcard": true, "regexp": true, "ids": true, "query_string": true,
	"match_all": true, "match_none": true,
}

// checkSearchBody admits a _search body and returns it with OpenSearch's search timeout set to timeout, so a search
// stops on the cluster when its answer could no longer arrive.
func checkSearchBody(raw []byte, timeout time.Duration) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var body map[string]any
	if err := dec.Decode(&body); err != nil || body == nil {
		return nil, invalidArgument("body must be an OpenSearch _search body, a JSON object")
	}
	if dec.More() {
		return nil, invalidArgument("body must be one JSON object")
	}
	keys := make([]string, 0, len(body))
	for k := range body {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if !searchTopLevelKeys[k] {
			return nil, invalidArgument("body.%s is not allowed; a log search may send %s", k, strings.Join(sortedKeys(searchTopLevelKeys), ", "))
		}
	}
	if err := checkSearchValue("body", body, 0); err != nil {
		return nil, err
	}
	from, err := searchInt(body, "from", 0)
	if err != nil {
		return nil, err
	}
	size, err := searchInt(body, "size", 10)
	if err != nil {
		return nil, err
	}
	// Each is bounded first, so the sum cannot wrap.
	if from < 0 || size < 0 || size > MaxSearchResults || from > MaxSearchResults-size {
		return nil, invalidArgument("from + size must be between 0 and %d; page with search_after", MaxSearchResults)
	}
	if q, ok := body["query"]; ok {
		if err := checkQuery("body.query", q, 0); err != nil {
			return nil, err
		}
	}
	if s, ok := body["sort"]; ok {
		if err := checkSort("body.sort", s); err != nil {
			return nil, err
		}
	}
	for _, k := range []string{"aggs", "aggregations"} {
		if aggs, ok := body[k]; ok {
			if err := checkSearchAggs("body."+k, aggs, 1); err != nil {
				return nil, err
			}
		}
	}
	if timeout > 0 {
		body["timeout"] = fmt.Sprintf("%dms", timeout.Milliseconds())
	} else {
		delete(body, "timeout")
	}
	out, err := json.Marshal(body)
	if err != nil {
		return nil, invalidArgument("body cannot be encoded again: %v", err)
	}
	return out, nil
}

// checkSearchValue refuses the forbidden keys anywhere in v, a terms lookup, and nesting past maxSearchNesting.
func checkSearchValue(path string, v any, depth int) error {
	if depth > maxSearchNesting {
		return invalidArgument("%s nests deeper than %d levels", path, maxSearchNesting)
	}
	switch t := v.(type) {
	case map[string]any:
		for k, child := range t {
			if why, ok := searchForbiddenKeys[k]; ok {
				return invalidArgument("%s.%s: %s", path, k, why)
			}
			if k == "terms" {
				if err := checkTermsQuery(path+".terms", child); err != nil {
					return err
				}
			}
			if err := checkSearchValue(path+"."+k, child, depth+1); err != nil {
				return err
			}
		}
	case []any:
		for i, child := range t {
			if err := checkSearchValue(fmt.Sprintf("%s[%d]", path, i), child, depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkTermsQuery refuses a terms lookup, {"terms": {"field": {"index": ..., "id": ..., "path": ...}}}, which reads
// the terms from a document of any index. A terms aggregation has an object under field too, so only the query form,
// where a field maps to an object, is refused; an aggregation's field is a string.
func checkTermsQuery(path string, v any) error {
	m, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	for k, child := range m {
		if inner, ok := child.(map[string]any); ok {
			if _, lookup := inner["index"]; lookup {
				return invalidArgument("%s.%s: a terms lookup reads other documents", path, k)
			}
		}
	}
	return nil
}

// checkSearchAggs admits aggregations of the allowed types, nested at most MaxSearchAggDepth deep, whose terms ask
// for at most MaxSearchAggSize buckets.
func checkSearchAggs(path string, v any, depth int) error {
	if depth > MaxSearchAggDepth {
		return invalidArgument("%s: aggregations nest deeper than %d levels", path, MaxSearchAggDepth)
	}
	aggs, ok := v.(map[string]any)
	if !ok {
		return invalidArgument("%s must be an object of aggregations", path)
	}
	for name, def := range aggs {
		d, ok := def.(map[string]any)
		if !ok {
			return invalidArgument("%s.%s must be an object", path, name)
		}
		for k, body := range d {
			switch {
			case k == "aggs" || k == "aggregations":
				if err := checkSearchAggs(path+"."+name+"."+k, body, depth+1); err != nil {
					return err
				}
			case k == "meta":
			case searchAggTypes[k]:
				switch k {
				case "terms":
					if size, err := searchInt(body, "size", 10); err != nil {
						return err
					} else if size > MaxSearchAggSize {
						return invalidArgument("%s.%s.terms.size must be at most %d", path, name, MaxSearchAggSize)
					}
				case "filter":
					if err := checkQuery(path+"."+name+".filter", body, 0); err != nil {
						return err
					}
				case "filters":
					if err := checkFiltersAgg(path+"."+name+".filters", body); err != nil {
						return err
					}
				}
			default:
				return invalidArgument("%s.%s: aggregation %s is not allowed; a log search may run %s",
					path, name, k, strings.Join(sortedKeys(searchAggTypes), ", "))
			}
		}
	}
	return nil
}

// checkSort checks the queries a sort holds: the filter of a sort on a nested field, which picks the nested
// documents a sort value comes from, at every level of nested, and nested_filter, its older form. A sort is a field
// name, an object of fields, or a list of either.
func checkSort(path string, v any) error {
	switch s := v.(type) {
	case []any:
		for i, item := range s {
			if err := checkSort(fmt.Sprintf("%s[%d]", path, i), item); err != nil {
				return err
			}
		}
	case map[string]any:
		for field, spec := range s {
			opts, ok := spec.(map[string]any)
			if !ok {
				continue
			}
			if f, ok := opts["nested_filter"]; ok {
				if err := checkQuery(path+"."+field+".nested_filter", f, 0); err != nil {
					return err
				}
			}
			if err := checkSortNested(path+"."+field+".nested", opts["nested"]); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkSortNested checks the filter of a sort's nested option and of the nested options inside it. checkSearchValue
// has bounded how deep they nest.
func checkSortNested(path string, v any) error {
	if v == nil {
		return nil
	}
	nested, ok := v.(map[string]any)
	if !ok {
		return invalidArgument("%s must be an object", path)
	}
	if f, ok := nested["filter"]; ok {
		if err := checkQuery(path+".filter", f, 0); err != nil {
			return err
		}
	}
	return checkSortNested(path+".nested", nested["nested"])
}

// checkFiltersAgg checks the queries of a filters aggregation, named ({"filters": {"a": q}}) or not ([q, ...]).
func checkFiltersAgg(path string, v any) error {
	m, ok := v.(map[string]any)
	if !ok {
		return invalidArgument("%s must be an object", path)
	}
	switch fs := m["filters"].(type) {
	case map[string]any:
		for name, q := range fs {
			if err := checkQuery(path+".filters."+name, q, 0); err != nil {
				return err
			}
		}
	case []any:
		for i, q := range fs {
			if err := checkQuery(fmt.Sprintf("%s.filters[%d]", path, i), q, 0); err != nil {
				return err
			}
		}
	default:
		return invalidArgument("%s.filters must be an object or a list of queries", path)
	}
	return nil
}

// checkQuery admits a query whose every clause is one of the allowed types: the compound ones, whose inner queries
// are checked the same way, and the leaf ones. It makes the pattern queries cheaper to run: query_string may not
// start a term with a wildcard, and neither may a wildcard query.
func checkQuery(path string, v any, depth int) error {
	if depth > maxSearchNesting {
		return invalidArgument("%s nests deeper than %d levels", path, maxSearchNesting)
	}
	clause, ok := v.(map[string]any)
	if !ok || len(clause) != 1 {
		return invalidArgument("%s must be an object holding one query", path)
	}
	for kind, body := range clause {
		at := path + "." + kind
		if def, compound := searchCompoundQueries[kind]; compound {
			b, ok := body.(map[string]any)
			if !ok {
				return invalidArgument("%s must be an object", at)
			}
			if err := checkCompoundKeys(at, kind, def, b); err != nil {
				return err
			}
			for _, key := range def.queries {
				switch q := b[key].(type) {
				case nil:
				case []any:
					for i, item := range q {
						if err := checkQuery(fmt.Sprintf("%s.%s[%d]", at, key, i), item, depth+1); err != nil {
							return err
						}
					}
				default:
					if err := checkQuery(at+"."+key, q, depth+1); err != nil {
						return err
					}
				}
			}
			continue
		}
		if !searchLeafQueries[kind] {
			return invalidArgument("%s: query type %s is not allowed; a log search may use %s", path, kind,
				strings.Join(append(sortedKeys(searchLeafQueries), compoundQueryNames()...), ", "))
		}
		switch kind {
		case "query_string":
			b, ok := body.(map[string]any)
			if !ok {
				return invalidArgument("%s must be an object", at)
			}
			b["allow_leading_wildcard"] = false
		case "wildcard":
			if err := checkWildcard(at, body); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkCompoundKeys refuses a key of a compound query that is neither one of its query keys nor a parameter.
func checkCompoundKeys(path, kind string, def compoundQuery, body map[string]any) error {
	for _, k := range slices.Sorted(maps.Keys(body)) {
		if !slices.Contains(def.queries, k) && !slices.Contains(def.params, k) && !slices.Contains(compoundQueryParams, k) {
			allowed := slices.Concat(def.queries, def.params, compoundQueryParams)
			return invalidArgument("%s.%s is not allowed; %s takes %s", path, k, kind, strings.Join(allowed, ", "))
		}
	}
	return nil
}

// checkWildcard refuses a wildcard pattern that starts with * or ?, which makes OpenSearch walk every term of the
// field. The pattern is the field's value, or its value or wildcard parameter.
func checkWildcard(path string, v any) error {
	fields, ok := v.(map[string]any)
	if !ok {
		return invalidArgument("%s must be an object", path)
	}
	for field, spec := range fields {
		patterns := []any{spec}
		if m, ok := spec.(map[string]any); ok {
			patterns = []any{m["value"], m["wildcard"]}
		}
		for _, p := range patterns {
			if s, ok := p.(string); ok && (strings.HasPrefix(s, "*") || strings.HasPrefix(s, "?")) {
				return invalidArgument("%s.%s: a pattern may not start with * or ?", path, field)
			}
		}
	}
	return nil
}

func compoundQueryNames() []string {
	out := make([]string, 0, len(searchCompoundQueries))
	for k := range searchCompoundQueries {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// searchInt reads an integer field of an object, or def when it is absent.
func searchInt(v any, key string, def int64) (int64, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return def, nil
	}
	raw, ok := m[key]
	if !ok {
		return def, nil
	}
	n, ok := raw.(json.Number)
	if !ok {
		return 0, invalidArgument("%s must be a number", key)
	}
	i, err := n.Int64()
	if err != nil {
		return 0, invalidArgument("%s must be an integer", key)
	}
	return i, nil
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
