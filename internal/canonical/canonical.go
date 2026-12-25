// Package canonical implements the OlyTheaterRelay route whitelist and the
// canonicalization rules for query parameters and cache keys.
package canonical

import (
	"errors"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Category classifies a whitelisted TMDB route for TTL / caching decisions.
type Category int

const (
	CategoryConfig Category = iota
	CategoryTrending
	CategoryList
	CategoryDiscover
	CategoryDetail
	CategorySeason
	CategorySearch
)

// Route describes a validated /v1/tmdb/* request path.
type Route struct {
	// UpstreamPath is the TMDB v3 path (without the /3 prefix), e.g. "/movie/693134".
	UpstreamPath string
	Category     Category
	Paged        bool
	IncludeAdult bool
}

// Policy controls cache lifetimes for a canonical request.
type Policy struct {
	FreshSeconds int64
	StaleSeconds int64 // total lifetime from store time until hard expiry
	Persist      bool  // whether the entry may be written to the disk (L2) cache
}

// CanonicalRequest is the normalized form of a TMDB relay request.
type CanonicalRequest struct {
	UpstreamPath string
	Query        string // canonical, RFC 3986 encoded query string (no leading '?')
	CacheKey     string
	Policy       Policy
}

var (
	idRe         = regexp.MustCompile(`^\d{1,9}$`)
	externalIDRe = regexp.MustCompile(`^(tt\d{5,12}|\d{1,9})$`)
	regionRe     = regexp.MustCompile(`^[A-Z]{2}$`)
)

// ResolveTMDB validates a decoded request path against the route whitelist.
func ResolveTMDB(path string) (Route, bool) {
	const prefix = "/v1/tmdb/"
	if !strings.HasPrefix(path, prefix) {
		return Route{}, false
	}
	rest := strings.TrimPrefix(path, prefix)
	if rest == "" || strings.HasSuffix(rest, "/") {
		return Route{}, false
	}
	segs := strings.Split(rest, "/")
	for _, s := range segs {
		if s == "" {
			return Route{}, false
		}
	}

	switch segs[0] {
	case "configuration":
		if len(segs) == 1 {
			return Route{UpstreamPath: "/configuration", Category: CategoryConfig}, true
		}
	case "genre":
		if len(segs) == 3 && (segs[1] == "movie" || segs[1] == "tv") && segs[2] == "list" {
			return Route{UpstreamPath: "/genre/" + segs[1] + "/list", Category: CategoryConfig}, true
		}
	case "trending":
		if len(segs) == 3 && oneOf(segs[1], "all", "movie", "tv") && oneOf(segs[2], "day", "week") {
			return Route{
				UpstreamPath: "/trending/" + segs[1] + "/" + segs[2],
				Category:     CategoryTrending,
				Paged:        true,
			}, true
		}
	case "movie":
		if len(segs) == 2 {
			if oneOf(segs[1], "popular", "top_rated", "now_playing", "upcoming") {
				return Route{UpstreamPath: "/movie/" + segs[1], Category: CategoryList, Paged: true}, true
			}
			if idRe.MatchString(segs[1]) {
				return Route{UpstreamPath: "/movie/" + segs[1], Category: CategoryDetail}, true
			}
		}
	case "tv":
		if len(segs) == 2 {
			if oneOf(segs[1], "popular", "top_rated", "on_the_air", "airing_today") {
				return Route{UpstreamPath: "/tv/" + segs[1], Category: CategoryList, Paged: true}, true
			}
			if idRe.MatchString(segs[1]) {
				return Route{UpstreamPath: "/tv/" + segs[1], Category: CategoryDetail}, true
			}
		}
		if len(segs) == 4 && segs[2] == "season" && idRe.MatchString(segs[1]) && idRe.MatchString(segs[3]) {
			return Route{UpstreamPath: "/tv/" + segs[1] + "/season/" + segs[3], Category: CategorySeason}, true
		}
	case "discover":
		if len(segs) == 2 && oneOf(segs[1], "movie", "tv") {
			return Route{
				UpstreamPath: "/discover/" + segs[1],
				Category:     CategoryDiscover,
				Paged:        true,
				IncludeAdult: true,
			}, true
		}
	case "collection":
		if len(segs) == 2 && idRe.MatchString(segs[1]) {
			return Route{UpstreamPath: "/collection/" + segs[1], Category: CategoryDetail}, true
		}
	case "person":
		if len(segs) == 2 && idRe.MatchString(segs[1]) {
			return Route{UpstreamPath: "/person/" + segs[1], Category: CategoryDetail}, true
		}
		if len(segs) == 3 && idRe.MatchString(segs[1]) && segs[2] == "combined_credits" {
			return Route{UpstreamPath: "/person/" + segs[1] + "/combined_credits", Category: CategoryDetail}, true
		}
	case "search":
		if len(segs) == 2 && oneOf(segs[1], "multi", "movie", "tv", "person", "collection") {
			return Route{
				UpstreamPath: "/search/" + segs[1],
				Category:     CategorySearch,
				Paged:        true,
				IncludeAdult: true,
			}, true
		}
	case "find":
		if len(segs) == 2 && externalIDRe.MatchString(segs[1]) {
			return Route{UpstreamPath: "/find/" + segs[1], Category: CategorySearch}, true
		}
	}
	return Route{}, false
}

func oneOf(v string, opts ...string) bool {
	for _, o := range opts {
		if v == o {
			return true
		}
	}
	return false
}

// Pair is a decoded query key/value pair.
type Pair struct {
	Key   string
	Value string
}

// ParseRawQuery parses a raw query string using RFC 3986 percent-decoding
// semantics (a literal '+' stays '+' instead of turning into a space, matching
// Swift's URLComponents.queryItems on the client side).
func ParseRawQuery(raw string) ([]Pair, error) {
	if raw == "" {
		return nil, nil
	}
	parts := strings.Split(raw, "&")
	pairs := make([]Pair, 0, len(parts))
	for _, part := range parts {
		if part == "" {
			continue
		}
		k, v, _ := strings.Cut(part, "=")
		dk, err := url.PathUnescape(k)
		if err != nil {
			return nil, errors.New("invalid query key encoding")
		}
		dv, err := url.PathUnescape(v)
		if err != nil {
			return nil, errors.New("invalid query value encoding")
		}
		pairs = append(pairs, Pair{Key: dk, Value: dv})
	}
	return pairs, nil
}

// PercentEncode encodes s per RFC 3986 (only unreserved characters stay raw).
func PercentEncode(s string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '.' || c == '_' || c == '~' {
			b.WriteByte(c)
		} else {
			b.WriteByte('%')
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&0x0f])
		}
	}
	return b.String()
}

// SignatureQuery returns the canonical sorted query string used for request
// signing (matches the Swift RelayRequestSigner implementation).
func SignatureQuery(pairs []Pair) string {
	if len(pairs) == 0 {
		return ""
	}
	type encoded struct{ k, v string }
	items := make([]encoded, len(pairs))
	for i, p := range pairs {
		items[i] = encoded{PercentEncode(p.Key), PercentEncode(p.Value)}
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].k != items[j].k {
			return items[i].k < items[j].k
		}
		return items[i].v < items[j].v
	})
	var b strings.Builder
	for i, it := range items {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(it.k)
		b.WriteByte('=')
		b.WriteString(it.v)
	}
	return b.String()
}

var allowedParams = map[string]struct{}{
	"language": {}, "page": {}, "region": {}, "query": {},
	"year": {}, "primary_release_year": {}, "first_air_date_year": {},
	"include_adult": {}, "append_to_response": {}, "external_source": {},
	"sort_by": {}, "with_genres": {}, "without_genres": {},
	"with_people": {}, "without_people": {}, "with_companies": {}, "without_companies": {},
	"with_keywords": {}, "without_keywords": {}, "with_cast": {}, "with_crew": {},
	"with_networks": {}, "with_original_language": {},
	"with_watch_providers": {}, "watch_region": {}, "with_watch_monetization_types": {},
	"with_release_type": {}, "with_status": {}, "with_type": {},
	"with_runtime.gte": {}, "with_runtime.lte": {},
	"vote_average.gte": {}, "vote_average.lte": {}, "vote_count.gte": {}, "vote_count.lte": {},
	"primary_release_date.gte": {}, "primary_release_date.lte": {},
	"first_air_date.gte": {}, "first_air_date.lte": {},
	"release_date.gte": {}, "release_date.lte": {},
	"air_date.gte": {}, "air_date.lte": {},
	"certification": {}, "certification.gte": {}, "certification.lte": {},
	"include_video": {}, "include_null_first_air_dates": {}, "timezone": {},
	"monetization_types": {},
}

var appendAllowed = map[string]struct{}{
	"credits": {}, "combined_credits": {}, "movie_credits": {}, "tv_credits": {},
	"images": {}, "videos": {}, "external_ids": {},
	"recommendations": {}, "similar": {}, "release_dates": {}, "content_ratings": {},
}

var commaListParams = map[string]struct{}{
	"with_genres": {}, "without_genres": {},
	"with_people": {}, "without_people": {},
	"with_companies": {}, "without_companies": {},
	"with_keywords": {}, "without_keywords": {},
	"with_cast": {}, "with_crew": {}, "with_networks": {},
	"with_watch_providers": {}, "with_watch_monetization_types": {},
	"with_release_type": {}, "monetization_types": {},
}

// NormalizeLanguage buckets locale variants into a small fixed set.
func NormalizeLanguage(v string) string {
	v = strings.ToLower(strings.TrimSpace(v))
	v = strings.ReplaceAll(v, "_", "-")
	if v == "" {
		return "en-US"
	}
	primary, rest, _ := strings.Cut(v, "-")
	switch primary {
	case "zh":
		if strings.Contains(rest, "hant") || strings.Contains(rest, "tw") ||
			strings.Contains(rest, "hk") || strings.Contains(rest, "mo") {
			return "zh-TW"
		}
		return "zh-CN"
	case "en":
		return "en-US"
	case "ja":
		return "ja-JP"
	case "ko":
		return "ko-KR"
	case "fr":
		return "fr-FR"
	case "de":
		return "de-DE"
	case "es":
		return "es-ES"
	case "it":
		return "it-IT"
	case "pt":
		return "pt-BR"
	case "ru":
		return "ru-RU"
	case "hi":
		return "hi-IN"
	default:
		return "en-US"
	}
}

func normalizeQueryText(v string) string {
	return strings.ToLower(strings.Join(strings.Fields(v), " "))
}

func normalizeCommaList(v string, allow map[string]struct{}) string {
	seen := make(map[string]struct{})
	var out []string
	for _, item := range strings.Split(v, ",") {
		item = strings.ToLower(strings.TrimSpace(item))
		if item == "" {
			continue
		}
		if allow != nil {
			if _, ok := allow[item]; !ok {
				continue
			}
		}
		if _, ok := seen[item]; ok {
			continue
		}
		seen[item] = struct{}{}
		out = append(out, item)
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}

// CanonicalizeQuery filters and normalizes query parameters for a route.
// It returns the canonical encoded query string and the parsed page value.
func CanonicalizeQuery(r Route, pairs []Pair) (string, int) {
	vals := make(map[string]string, len(pairs))
	for _, p := range pairs {
		vals[p.Key] = p.Value
	}
	out := make(map[string]string, len(vals))

	for k, v := range vals {
		if _, ok := allowedParams[k]; !ok {
			continue
		}
		switch k {
		case "include_adult":
			continue // handled below
		case "page":
			continue // handled below
		case "language":
			out[k] = NormalizeLanguage(v)
		case "region", "watch_region":
			v = strings.ToUpper(strings.TrimSpace(v))
			if regionRe.MatchString(v) {
				out[k] = v
			}
		case "query":
			if n := normalizeQueryText(v); n != "" {
				out[k] = n
			}
		case "append_to_response":
			if n := normalizeCommaList(v, appendAllowed); n != "" {
				out[k] = n
			}
		default:
			if _, ok := commaListParams[k]; ok {
				if n := normalizeCommaList(v, nil); n != "" {
					out[k] = n
				}
				continue
			}
			if v = strings.TrimSpace(v); v != "" {
				out[k] = v
			}
		}
	}

	if r.IncludeAdult {
		out["include_adult"] = "false"
	}
	page := 1
	if r.Paged {
		if raw, ok := vals["page"]; ok {
			if n, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil {
				page = n
			}
		}
		if page < 1 {
			page = 1
		}
		if page > 500 {
			page = 500
		}
		out["page"] = strconv.Itoa(page)
	}

	keys := make([]string, 0, len(out))
	for k := range out {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(PercentEncode(k))
		b.WriteByte('=')
		b.WriteString(PercentEncode(out[k]))
	}
	return b.String(), page
}

// PolicyFor returns the cache policy for a route/page combination.
func PolicyFor(r Route, page int) Policy {
	const (
		hour = int64(3600)
		day  = 24 * hour
		min  = int64(60)
	)
	switch r.Category {
	case CategoryConfig:
		return Policy{FreshSeconds: 7 * day, StaleSeconds: 31 * day, Persist: true}
	case CategoryTrending:
		return Policy{FreshSeconds: 2 * hour, StaleSeconds: 5 * hour, Persist: true}
	case CategoryList:
		return Policy{FreshSeconds: 3 * hour, StaleSeconds: 7 * hour, Persist: true}
	case CategoryDiscover:
		if page > 5 {
			return Policy{FreshSeconds: 1 * hour, StaleSeconds: 90 * min, Persist: false}
		}
		return Policy{FreshSeconds: 2 * hour, StaleSeconds: 5 * hour, Persist: true}
	case CategoryDetail:
		return Policy{FreshSeconds: 24 * hour, StaleSeconds: 7*day + 12*hour, Persist: true}
	case CategorySeason:
		return Policy{FreshSeconds: 12 * hour, StaleSeconds: 3*day + 6*hour, Persist: true}
	case CategorySearch:
		return Policy{FreshSeconds: 15 * min, StaleSeconds: 25 * min, Persist: false}
	}
	return Policy{FreshSeconds: 15 * min, StaleSeconds: 25 * min, Persist: false}
}

// Canonicalize builds the canonical request for a resolved route.
func Canonicalize(r Route, requestPath string, rawQuery string) (CanonicalRequest, error) {
	pairs, err := ParseRawQuery(rawQuery)
	if err != nil {
		return CanonicalRequest{}, err
	}
	q, page := CanonicalizeQuery(r, pairs)
	key := "https://cache.olytheater.internal" + requestPath
	if q != "" {
		key += "?" + q
	}
	return CanonicalRequest{
		UpstreamPath: r.UpstreamPath,
		Query:        q,
		CacheKey:     key,
		Policy:       PolicyFor(r, page),
	}, nil
}
