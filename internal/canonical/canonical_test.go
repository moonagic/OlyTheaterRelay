package canonical

import "testing"

func TestResolveTMDB(t *testing.T) {
	valid := []struct {
		path string
		up   string
		cat  Category
	}{
		{"/v1/tmdb/configuration", "/configuration", CategoryConfig},
		{"/v1/tmdb/genre/movie/list", "/genre/movie/list", CategoryConfig},
		{"/v1/tmdb/genre/tv/list", "/genre/tv/list", CategoryConfig},
		{"/v1/tmdb/trending/all/day", "/trending/all/day", CategoryTrending},
		{"/v1/tmdb/trending/tv/week", "/trending/tv/week", CategoryTrending},
		{"/v1/tmdb/movie/popular", "/movie/popular", CategoryList},
		{"/v1/tmdb/movie/top_rated", "/movie/top_rated", CategoryList},
		{"/v1/tmdb/movie/now_playing", "/movie/now_playing", CategoryList},
		{"/v1/tmdb/movie/upcoming", "/movie/upcoming", CategoryList},
		{"/v1/tmdb/tv/on_the_air", "/tv/on_the_air", CategoryList},
		{"/v1/tmdb/tv/airing_today", "/tv/airing_today", CategoryList},
		{"/v1/tmdb/discover/movie", "/discover/movie", CategoryDiscover},
		{"/v1/tmdb/discover/tv", "/discover/tv", CategoryDiscover},
		{"/v1/tmdb/movie/693134", "/movie/693134", CategoryDetail},
		{"/v1/tmdb/tv/123", "/tv/123", CategoryDetail},
		{"/v1/tmdb/tv/123/season/2", "/tv/123/season/2", CategorySeason},
		{"/v1/tmdb/collection/10", "/collection/10", CategoryDetail},
		{"/v1/tmdb/person/42", "/person/42", CategoryDetail},
		{"/v1/tmdb/search/multi", "/search/multi", CategorySearch},
		{"/v1/tmdb/search/collection", "/search/collection", CategorySearch},
		{"/v1/tmdb/find/tt0133093", "/find/tt0133093", CategorySearch},
		{"/v1/tmdb/find/603", "/find/603", CategorySearch},
	}
	for _, tc := range valid {
		r, ok := ResolveTMDB(tc.path)
		if !ok {
			t.Errorf("expected %q valid", tc.path)
			continue
		}
		if r.UpstreamPath != tc.up || r.Category != tc.cat {
			t.Errorf("%q => %q/%d, want %q/%d", tc.path, r.UpstreamPath, r.Category, tc.up, tc.cat)
		}
	}

	invalid := []string{
		"/v1/tmdb/",
		"/v1/tmdb/configuration/",
		"/v1/tmdb/configuration/extra",
		"/v1/tmdb/movie/abc",
		"/v1/tmdb/movie/1234567890",
		"/v1/tmdb/movie/123/extra",
		"/v1/tmdb/tv/123/season/x",
		"/v1/tmdb/tv/123/season/1/extra",
		"/v1/tmdb/search/foo",
		"/v1/tmdb/find/bad",
		"/v1/tmdb/genre/person/list",
		"/v1/tmdb/trending/all/month",
		"/v1/tmdb//movie/1",
		"/v2/tmdb/movie/1",
	}
	for _, p := range invalid {
		if _, ok := ResolveTMDB(p); ok {
			t.Errorf("expected %q invalid", p)
		}
	}
}

func TestSignatureQuery(t *testing.T) {
	pairs := []Pair{
		{Key: "page", Value: "1"},
		{Key: "language", Value: "zh-CN"},
		{Key: "query", Value: "hello world & more"},
	}
	got := SignatureQuery(pairs)
	want := "language=zh-CN&page=1&query=hello%20world%20%26%20more"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	// '+' must not be treated as a space during parsing.
	parsed, err := ParseRawQuery("query=a+b&page=1")
	if err != nil {
		t.Fatal(err)
	}
	if got := SignatureQuery(parsed); got != "page=1&query=a%2Bb" {
		t.Fatalf("got %q", got)
	}
}

func TestCanonicalizeQueryRules(t *testing.T) {
	r, _ := ResolveTMDB("/v1/tmdb/discover/movie")
	cases := []struct {
		raw  string
		want string
	}{
		{"page=1&language=zh-Hans-CN&with_genres=878,28&_=abc", "include_adult=false&language=zh-CN&page=1&with_genres=28%2C878"},
		{"with_genres=28,878&language=zh-CN&page=1", "include_adult=false&language=zh-CN&page=1&with_genres=28%2C878"},
		{"language=zh-Hant-TW&page=999&include_adult=true", "include_adult=false&language=zh-TW&page=500"},
		{"language=en-GB&page=-3&region=us", "include_adult=false&language=en-US&page=1&region=US"},
		{"language=xx-YY&region=USA", "include_adult=false&language=en-US&page=1"},
		{"page=abc", "include_adult=false&page=1"},
		{"language=zh-HK", "include_adult=false&language=zh-TW&page=1"},
	}
	for _, tc := range cases {
		pairs, err := ParseRawQuery(tc.raw)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := CanonicalizeQuery(r, pairs)
		if got != tc.want {
			t.Errorf("raw %q:\n got %q\nwant %q", tc.raw, got, tc.want)
		}
	}
}

func TestCanonicalizeAppendAndSearch(t *testing.T) {
	r, _ := ResolveTMDB("/v1/tmdb/movie/693134")
	pairs, _ := ParseRawQuery("append_to_response=videos,credits,images,credits,evil&language=zh-CN")
	got, _ := CanonicalizeQuery(r, pairs)
	want := "append_to_response=credits%2Cimages%2Cvideos&language=zh-CN"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}

	sr, _ := ResolveTMDB("/v1/tmdb/search/multi")
	pairs, _ = ParseRawQuery("query=%20%20Dune%20%20Part%20TWO%20&page=2")
	got, _ = CanonicalizeQuery(sr, pairs)
	want = "include_adult=false&page=2&query=dune%20part%20two"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestCanonicalizeCacheKeyAndPolicy(t *testing.T) {
	r, _ := ResolveTMDB("/v1/tmdb/discover/movie")
	a, err := Canonicalize(r, "/v1/tmdb/discover/movie", "language=zh-Hans&page=6&with_genres=28,878")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := Canonicalize(r, "/v1/tmdb/discover/movie", "with_genres=878,28&page=6&language=zh-CN")
	if a.CacheKey != b.CacheKey {
		t.Fatalf("cache keys differ:\n%q\n%q", a.CacheKey, b.CacheKey)
	}
	if a.Policy.Persist || a.Policy.FreshSeconds != 3600 || a.Policy.StaleSeconds != 5400 {
		t.Fatalf("unexpected discover page>5 policy: %+v", a.Policy)
	}
	c, _ := Canonicalize(r, "/v1/tmdb/discover/movie", "page=5")
	if !c.Policy.Persist || c.Policy.FreshSeconds != 7200 {
		t.Fatalf("unexpected discover page<=5 policy: %+v", c.Policy)
	}
	if _, err := Canonicalize(r, "/v1/tmdb/discover/movie", "query=%zz"); err == nil {
		t.Fatal("expected invalid escape error")
	}
}
