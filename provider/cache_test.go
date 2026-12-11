package provider

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-plugin-tmdb/metadata"
	"golang.org/x/time/rate"
)

const testWaitTimeout = 5 * time.Second

func waitSignal(t *testing.T, ch <-chan struct{}, desc string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(testWaitTimeout):
		t.Fatalf("timed out waiting for %s", desc)
	}
}

func waitUntil(t *testing.T, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(testWaitTimeout)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", desc)
		}
		time.Sleep(time.Millisecond)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestNewClientConfiguresIdleConnectionPool(t *testing.T) {
	t.Parallel()

	client := NewClient(50)
	tr, ok := client.httpClient.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("httpClient.Transport = %T, want *http.Transport", client.httpClient.Transport)
	}
	if tr == http.DefaultTransport {
		t.Fatal("client transport aliases http.DefaultTransport")
	}
	if tr.MaxIdleConnsPerHost != httpMaxIdlePerHost {
		t.Fatalf("MaxIdleConnsPerHost = %d, want %d", tr.MaxIdleConnsPerHost, httpMaxIdlePerHost)
	}
	if tr.MaxIdleConns != httpMaxIdleConns {
		t.Fatalf("MaxIdleConns = %d, want %d", tr.MaxIdleConns, httpMaxIdleConns)
	}
}

func TestNewHTTPClientFromPreservesCustomRoundTripper(t *testing.T) {
	t.Parallel()

	called := false
	custom := roundTripFunc(func(*http.Request) (*http.Response, error) {
		called = true
		return nil, errors.New("custom transport")
	})

	httpClient := newHTTPClientFrom(custom)
	if httpClient.Timeout != 30*time.Second {
		t.Fatalf("Timeout = %v, want 30s", httpClient.Timeout)
	}
	if httpClient.Transport == nil {
		t.Fatal("Transport = nil, want custom RoundTripper")
	}
	_, _ = httpClient.Transport.RoundTrip(&http.Request{})
	if !called {
		t.Fatal("custom RoundTripper was not preserved")
	}

	nilClient := newHTTPClientFrom(nil)
	if nilClient.Timeout != 30*time.Second {
		t.Fatalf("nil-base Timeout = %v, want 30s", nilClient.Timeout)
	}
	if nilClient.Transport != nil {
		t.Fatalf("nil-base Transport = %T, want nil", nilClient.Transport)
	}
}

func TestInvalidMovieDetailDoesNotSurviveRecovery(t *testing.T) {
	t.Parallel()
	for _, body := range []string{`{}`, `{"id":101}`, `{"id":102,"title":"Other"}`, `{"success":false,"id":101,"title":"Other"}`} {
		t.Run(body, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					_, _ = w.Write([]byte(body))
					return
				}
				_, _ = w.Write([]byte(`{"id":101,"title":"Recovered"}`))
			}))
			defer server.Close()
			client := newKeyedTestClient(server.URL)
			if _, err := client.GetMovie(t.Context(), 101, "en"); err == nil {
				t.Fatal("accepted unusable movie detail")
			}
			if movie, err := client.GetMovie(t.Context(), 101, "en"); err != nil || movie.Title != "Recovered" {
				t.Fatalf("retry got %+v, %v", movie, err)
			}
		})
	}
}

func TestSeasonZeroRequiresExplicitCoordinates(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			_, _ = w.Write([]byte(`{"id":301,"episodes":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":301,"season_number":0,"episodes":[]}`))
	}))
	defer server.Close()
	c := newKeyedTestClient(server.URL)
	if _, err := c.GetSeason(t.Context(), 77, 0, "en"); err == nil {
		t.Fatal("missing season number accepted as specials")
	}
	if _, err := c.GetSeason(t.Context(), 77, 0, "en"); err != nil {
		t.Fatal(err)
	}
}

func TestSeasonRejectsConflictingEpisodeCoordinatesBeforeCaching(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/configuration" {
			_, _ = w.Write([]byte(`{"images":{"secure_base_url":"https://images.example/"}}`))
			return
		}
		switch calls.Add(1) {
		case 1:
			_, _ = w.Write([]byte(`{"id":302,"season_number":2,"episodes":[{"id":5,"episode_number":1,"season_number":1}]}`))
		case 2:
			_, _ = w.Write([]byte(`{"id":302,"season_number":2,"episodes":[{"id":5,"episode_number":1,"season_number":0}]}`))
		default:
			_, _ = w.Write([]byte(`{"id":302,"season_number":2,"episodes":[{"id":5,"episode_number":1}]}`))
		}
	}))
	defer server.Close()
	p := NewProviderWithClient(newKeyedTestClient(server.URL))
	req := metadata.EpisodesRequest{ProviderIDs: map[string]string{"tmdb": "77"}, SeasonNumber: 2}
	for _, wrong := range []int{1, 0} {
		if _, err := p.GetEpisodes(t.Context(), req); err == nil {
			t.Fatalf("accepted an episode from season %d in season 2", wrong)
		}
	}
	for range 2 {
		episodes, err := p.GetEpisodes(t.Context(), req)
		if err != nil || len(episodes) != 1 || episodes[0].SeasonNumber != 2 {
			t.Fatalf("episode without its own season should inherit season 2: %+v, %v", episodes, err)
		}
	}
	if calls.Load() != 3 {
		t.Fatalf("got %d requests, want only the corrected season cached", calls.Load())
	}
}

func TestClientCachesMovieTVAndSeasonResponses(t *testing.T) {
	t.Parallel()

	var (
		movieCalls   atomic.Int32
		tvCalls      atomic.Int32
		seasonCalls  atomic.Int32
		server2Calls atomic.Int32
		failNext     atomic.Bool
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failNext.Swap(false) {
			http.Error(w, `{"status_message":"Not found"}`, http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/movie/101":
			movieCalls.Add(1)
			_ = json.NewEncoder(w).Encode(MovieDetail{ID: 101, Title: "Test Movie " + r.URL.Query().Get("language")})
		case "/tv/202":
			tvCalls.Add(1)
			_ = json.NewEncoder(w).Encode(TVDetail{ID: 202, Name: "Test Show"})
		case "/tv/202/season/1":
			seasonCalls.Add(1)
			_ = json.NewEncoder(w).Encode(SeasonDetail{ID: 303, SeasonNumber: 1, Name: "Season 1", Episodes: []EpisodeDetail{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	server2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/tv/202":
			server2Calls.Add(1)
			_ = json.NewEncoder(w).Encode(TVDetail{ID: 202, Name: "Second Server Show"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server2.Close()

	client := newKeyedTestClient(server.URL)
	var nowMu sync.Mutex
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	client.movieCache.now = clock
	client.tvCache.now = clock
	client.seasonCache.now = clock

	// Errors are not cached.
	failNext.Store(true)
	if _, err := client.GetMovie(context.Background(), 101, "en-US"); err == nil {
		t.Fatal("expected 404 error")
	}

	// Repeat calls reuse cached entries; different language misses.
	m1, err := client.GetMovie(context.Background(), 101, "en-US")
	if err != nil {
		t.Fatalf("GetMovie(en-US): %v", err)
	}
	m2, err := client.GetMovie(context.Background(), 101, "en-US")
	if err != nil {
		t.Fatalf("GetMovie(en-US) repeat: %v", err)
	}
	if m1.Title != m2.Title || movieCalls.Load() != 1 {
		t.Fatalf("movieCalls = %d, want 1", movieCalls.Load())
	}
	if _, err := client.GetMovie(context.Background(), 101, "fr-FR"); err != nil {
		t.Fatalf("GetMovie(fr-FR): %v", err)
	}
	if movieCalls.Load() != 2 {
		t.Fatalf("movieCalls after second language = %d, want 2", movieCalls.Load())
	}

	// TV and Season repeat hits.
	for range 3 {
		if _, err := client.GetTV(context.Background(), 202, "en-US"); err != nil {
			t.Fatalf("GetTV: %v", err)
		}
		if _, err := client.GetSeason(context.Background(), 202, 1, "en-US"); err != nil {
			t.Fatalf("GetSeason: %v", err)
		}
	}
	if tvCalls.Load() != 1 || seasonCalls.Load() != 1 {
		t.Fatalf("tvCalls=%d seasonCalls=%d, want 1, 1", tvCalls.Load(), seasonCalls.Load())
	}

	// Expiry refreshes from upstream.
	nowMu.Lock()
	now = now.Add(responseCacheTTL + time.Second)
	nowMu.Unlock()
	if _, err := client.GetMovie(context.Background(), 101, "en-US"); err != nil {
		t.Fatalf("GetMovie after TTL: %v", err)
	}
	if movieCalls.Load() != 3 {
		t.Fatalf("movieCalls after TTL = %d, want 3", movieCalls.Load())
	}

	// Warm TV while fresh, then verify SetBaseURL invalidates the fresh entry
	// and serves from the new upstream.
	tvFresh, err := client.GetTV(context.Background(), 202, "en-US")
	if err != nil {
		t.Fatalf("GetTV warm before SetBaseURL: %v", err)
	}
	if tvFresh.Name != "Test Show" || tvCalls.Load() != 2 {
		t.Fatalf("warm GetTV = %q (calls=%d), want Test Show (calls=2)", tvFresh.Name, tvCalls.Load())
	}
	// Confirm the entry is cached before switching base URL.
	if _, err := client.GetTV(context.Background(), 202, "en-US"); err != nil {
		t.Fatalf("GetTV cached hit: %v", err)
	}
	if tvCalls.Load() != 2 {
		t.Fatalf("tvCalls before SetBaseURL = %d, want 2", tvCalls.Load())
	}

	client.SetBaseURL(server2.URL)
	tvAfterSwitch, err := client.GetTV(context.Background(), 202, "en-US")
	if err != nil {
		t.Fatalf("GetTV after SetBaseURL: %v", err)
	}
	if tvAfterSwitch.Name != "Second Server Show" {
		t.Fatalf("GetTV after SetBaseURL = %q, want %q", tvAfterSwitch.Name, "Second Server Show")
	}
	if server2Calls.Load() != 1 || tvCalls.Load() != 2 {
		t.Fatalf("server2Calls=%d tvCalls=%d, want 1, 2", server2Calls.Load(), tvCalls.Load())
	}
}

func TestResponseCacheCoalescesInflightAndHandlesCancellation(t *testing.T) {
	t.Parallel()

	t.Run("concurrent callers share one fetch", func(t *testing.T) {
		t.Parallel()
		cache := newResponseCache[string, int](5*time.Minute, 16, 0, 0, nil)
		started := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		unlock := func() { releaseOnce.Do(func() { close(release) }) }
		t.Cleanup(unlock)

		var calls atomic.Int32
		const callers = 8
		var wg sync.WaitGroup
		errs := make(chan error, callers)
		for range callers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				v, err := cache.getOrFetch(context.Background(), "k", func() cacheFetchFunc[int] {
					return func(context.Context, func() (time.Time, bool)) (int, int, error) {
						if calls.Add(1) == 1 {
							close(started)
						}
						<-release
						return 42, 8, nil
					}
				})
				if err != nil {
					errs <- err
				} else if v != 42 {
					errs <- errors.New("wrong value")
				}
			}()
		}

		waitSignal(t, started, "first fetch to start")
		waitUntil(t, "all callers to join inflight fetch", func() bool {
			cache.mu.Lock()
			defer cache.mu.Unlock()
			c := cache.inflight["k"]
			return c != nil && len(c.waiters) == callers
		})
		unlock()
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
		if calls.Load() != 1 {
			t.Fatalf("calls = %d, want 1", calls.Load())
		}
	})

	t.Run("canceling one waiter leaves shared fetch running for another", func(t *testing.T) {
		t.Parallel()
		cache := newResponseCache[string, string](5*time.Minute, 16, 0, 0, nil)
		started := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		unlock := func() { releaseOnce.Do(func() { close(release) }) }
		t.Cleanup(unlock)
		var calls atomic.Int32

		ctxA, cancelA := context.WithCancel(context.Background())
		defer cancelA()

		errA := make(chan error, 1)
		go func() {
			_, err := cache.getOrFetch(ctxA, "shared", func() cacheFetchFunc[string] {
				return func(fetchCtx context.Context, _ func() (time.Time, bool)) (string, int, error) {
					calls.Add(1)
					close(started)
					select {
					case <-release:
						return "ok", 2, nil
					case <-fetchCtx.Done():
						return "", 0, fetchCtx.Err()
					}
				}
			})
			errA <- err
		}()

		waitSignal(t, started, "shared fetch to start")
		resB := make(chan string, 1)
		errB := make(chan error, 1)
		go func() {
			v, err := cache.getOrFetch(context.Background(), "shared", func() cacheFetchFunc[string] {
				return func(context.Context, func() (time.Time, bool)) (string, int, error) {
					calls.Add(1)
					return "unexpected", 10, nil
				}
			})
			resB <- v
			errB <- err
		}()

		waitUntil(t, "second caller to join inflight fetch", func() bool {
			cache.mu.Lock()
			defer cache.mu.Unlock()
			c := cache.inflight["shared"]
			return c != nil && len(c.waiters) == 2
		})

		cancelA()
		select {
		case err := <-errA:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("caller A error = %v, want context.Canceled", err)
			}
		case <-time.After(testWaitTimeout):
			t.Fatal("timed out waiting for caller A cancellation")
		}

		unlock()
		select {
		case err := <-errB:
			if err != nil {
				t.Fatalf("caller B error = %v, want nil", err)
			}
		case <-time.After(testWaitTimeout):
			t.Fatal("timed out waiting for caller B completion")
		}
		if got := <-resB; got != "ok" {
			t.Fatalf("caller B value = %q, want ok", got)
		}
		if calls.Load() != 1 {
			t.Fatalf("calls = %d, want 1", calls.Load())
		}
	})

	t.Run("canceling sole waiter cancels upstream fetch", func(t *testing.T) {
		t.Parallel()
		cache := newResponseCache[string, string](5*time.Minute, 16, 0, 0, nil)
		started := make(chan struct{})
		fetchCanceled := make(chan struct{})

		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		done := make(chan error, 1)
		go func() {
			_, err := cache.getOrFetch(ctx, "sole", func() cacheFetchFunc[string] {
				return func(fetchCtx context.Context, _ func() (time.Time, bool)) (string, int, error) {
					close(started)
					<-fetchCtx.Done()
					close(fetchCanceled)
					return "", 0, fetchCtx.Err()
				}
			})
			done <- err
		}()

		waitSignal(t, started, "sole fetch to start")
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("caller error = %v, want context.Canceled", err)
			}
		case <-time.After(testWaitTimeout):
			t.Fatal("timed out waiting for sole waiter return")
		}
		waitSignal(t, fetchCanceled, "upstream fetch cancellation")
	})

	t.Run("abandoned fetch cannot overwrite newer cached response", func(t *testing.T) {
		t.Parallel()
		cache := newResponseCache[string, string](5*time.Minute, 16, 0, 0, nil)
		firstStarted := make(chan struct{})
		firstFinish := make(chan struct{})
		firstDone := make(chan struct{})
		var finishOnce sync.Once
		allowFirstFinish := func() { finishOnce.Do(func() { close(firstFinish) }) }
		t.Cleanup(allowFirstFinish)

		ctx1, cancel1 := context.WithCancel(context.Background())
		err1 := make(chan error, 1)
		go func() {
			_, err := cache.getOrFetch(ctx1, "k", func() cacheFetchFunc[string] {
				return func(context.Context, func() (time.Time, bool)) (string, int, error) {
					close(firstStarted)
					<-firstFinish
					defer close(firstDone)
					// Simulate decoding completing despite context cancellation.
					return "stale", 5, nil
				}
			})
			err1 <- err
		}()

		waitSignal(t, firstStarted, "first fetch to start")
		cache.mu.Lock()
		call1 := cache.inflight["k"]
		cache.mu.Unlock()
		if call1 == nil {
			t.Fatal("expected first call in inflight map")
		}
		cancel1()
		select {
		case err := <-err1:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("first caller error = %v, want context.Canceled", err)
			}
		case <-time.After(testWaitTimeout):
			t.Fatal("timed out waiting for first caller cancel")
		}

		// Replacement fetch completes and populates the cache.
		gotFresh, err := cache.getOrFetch(context.Background(), "k", func() cacheFetchFunc[string] {
			return func(context.Context, func() (time.Time, bool)) (string, int, error) {
				return "fresh", 5, nil
			}
		})
		if err != nil || gotFresh != "fresh" {
			t.Fatalf("replacement fetch = (%q, %v), want (fresh, nil)", gotFresh, err)
		}

		// Now let the abandoned first worker return successfully; wait for
		// call1.done (closed after the store check) and verify "fresh" remains.
		allowFirstFinish()
		waitSignal(t, firstDone, "abandoned worker to return")
		waitSignal(t, call1.done, "abandoned worker to finish completion path")

		gotAfter, err := cache.getOrFetch(context.Background(), "k", func() cacheFetchFunc[string] {
			return func(context.Context, func() (time.Time, bool)) (string, int, error) {
				return "unexpected", 10, nil
			}
		})
		if err != nil || gotAfter != "fresh" {
			t.Fatalf("cached value after abandoned fetch = (%q, %v), want (fresh, nil)", gotAfter, err)
		}
	})

	t.Run("evicts oldest entry when cap is reached", func(t *testing.T) {
		t.Parallel()
		cache := newResponseCache[int, int](5*time.Minute, 2, 0, 0, nil)
		t.Cleanup(cache.clear)
		now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
		cache.now = func() time.Time { return now }

		for i := 1; i <= 3; i++ {
			now = now.Add(time.Second)
			val := i * 10
			if _, err := cache.getOrFetch(context.Background(), i, func() cacheFetchFunc[int] {
				return func(context.Context, func() (time.Time, bool)) (int, int, error) {
					return val, 8, nil
				}
			}); err != nil {
				t.Fatalf("fetch %d: %v", i, err)
			}
		}
		cache.mu.Lock()
		defer cache.mu.Unlock()
		if len(cache.entries) != 2 {
			t.Fatalf("len(entries) = %d, want 2", len(cache.entries))
		}
		if _, exists := cache.entries[1]; exists {
			t.Fatal("expected oldest entry 1 to be evicted")
		}
	})
}

func TestResponseCacheBoundsBytesAndActivelyExpires(t *testing.T) {
	t.Parallel()

	t.Run("byte cap evicts oldest and skips oversized entries", func(t *testing.T) {
		t.Parallel()
		cache := newResponseCache[string, string](5*time.Minute, 16, 100, 60, nil)
		t.Cleanup(cache.clear)
		now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
		cache.now = func() time.Time { return now }

		put := func(key, val string, size int) {
			t.Helper()
			now = now.Add(time.Second)
			got, err := cache.getOrFetch(context.Background(), key, func() cacheFetchFunc[string] {
				return func(context.Context, func() (time.Time, bool)) (string, int, error) {
					return val, size, nil
				}
			})
			if err != nil || got != val {
				t.Fatalf("getOrFetch(%q) = (%q, %v), want (%q, nil)", key, got, err, val)
			}
		}

		put("a", "va", 40)
		put("b", "vb", 40)
		// Oversized entry (> maxEntryBytes=60) is returned to caller without
		// storing or evicting existing entries.
		put("huge", "vhuge", 75)

		cache.mu.Lock()
		if len(cache.entries) != 2 || cache.totalBytes != 80 {
			cache.mu.Unlock()
			t.Fatalf("after huge: len=%d totalBytes=%d, want 2, 80", len(cache.entries), cache.totalBytes)
		}
		if _, exists := cache.entries["huge"]; exists {
			cache.mu.Unlock()
			t.Fatal("oversized entry should not be cached")
		}
		cache.mu.Unlock()

		// Storing a 50-byte entry requires evicting oldest ("a", 40 bytes) so
		// total stays <= 100 (40 + 50 = 90).
		put("c", "vc", 50)

		cache.mu.Lock()
		defer cache.mu.Unlock()
		if len(cache.entries) != 2 || cache.totalBytes != 90 {
			t.Fatalf("after c: len=%d totalBytes=%d, want 2, 90", len(cache.entries), cache.totalBytes)
		}
		if _, exists := cache.entries["a"]; exists {
			t.Fatal("expected oldest entry a to be evicted for byte cap")
		}
		if _, exists := cache.entries["b"]; !exists {
			t.Fatal("expected entry b to remain")
		}
		if _, exists := cache.entries["c"]; !exists {
			t.Fatal("expected entry c to be cached")
		}
	})

	t.Run("expired entries are actively removed without new traffic", func(t *testing.T) {
		t.Parallel()
		cache := newResponseCache[string, string](20*time.Millisecond, 16, 1024, 0, nil)
		t.Cleanup(cache.clear)

		if _, err := cache.getOrFetch(context.Background(), "ephemeral", func() cacheFetchFunc[string] {
			return func(context.Context, func() (time.Time, bool)) (string, int, error) {
				return "payload", 128, nil
			}
		}); err != nil {
			t.Fatalf("getOrFetch: %v", err)
		}

		waitUntil(t, "expired entry to be actively pruned", func() bool {
			cache.mu.Lock()
			defer cache.mu.Unlock()
			return len(cache.entries) == 0 && cache.totalBytes == 0 && cache.cleanupTimer == nil
		})
	})
}

func TestCachedDetailsAreDeepCopiedPerCaller(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/configuration":
			_, _ = w.Write([]byte(`{"images":{"secure_base_url":"https://image.tmdb.org/t/p/"}}`))
		case "/movie/101":
			_ = json.NewEncoder(w).Encode(MovieDetail{
				ID:            101,
				Title:         "Original Movie",
				OriginCountry: []string{"US"},
				Genres:        []Genre{{ID: 1, Name: "Drama"}},
				ExternalIDs:   &ExternalIDs{IMDbID: "tt0000101"},
				Credits:       &Credits{Cast: []CastMember{{ID: 1, Name: "Actor One"}}},
				Images:        &ImageSet{Posters: []Image{{FilePath: "/p1.jpg"}}},
				ReleaseDates: &ReleaseDatesWrapper{Results: []ReleaseDateCountry{{
					ISO3166_1:    "US",
					ReleaseDates: []ReleaseDate{{Certification: "PG-13", Type: 3}},
				}}},
			})
		case "/tv/202":
			_ = json.NewEncoder(w).Encode(TVDetail{
				ID:            202,
				Name:          "Original Show",
				OriginCountry: []string{"GB"},
				Seasons:       []SeasonSummary{{SeasonNumber: 1, Name: "Season 1"}},
				Credits:       &Credits{Cast: []CastMember{{ID: 2, Name: "TV Actor"}}},
			})
		case "/tv/202/season/1":
			_ = json.NewEncoder(w).Encode(SeasonDetail{
				ID:           303,
				SeasonNumber: 1,
				Name:         "Season 1",
				ExternalIDs:  &ExternalIDs{TVDBID: 999},
				Episodes: []EpisodeDetail{{
					ID:            1,
					Name:          "Pilot",
					SeasonNumber:  1,
					EpisodeNumber: 1,
					Crew:          []CrewMember{{ID: 10, Name: "Director"}},
					GuestStars:    []CastMember{{ID: 20, Name: "Guest"}},
				}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := newKeyedTestClient(server.URL)
	p := NewProviderWithClient(client)
	ctx := context.Background()

	// Movie client cache isolation.
	m1, err := client.GetMovie(ctx, 101, "en-US")
	if err != nil {
		t.Fatalf("GetMovie 1: %v", err)
	}
	m1.Title = "Mutated"
	m1.OriginCountry[0] = "XX"
	m1.Genres[0].Name = "Mutated"
	m1.ExternalIDs.IMDbID = "tt9999999"
	m1.Credits.Cast[0].Name = "Mutated"
	m1.Images.Posters[0].FilePath = "/mutated.jpg"
	m1.ReleaseDates.Results[0].ReleaseDates[0].Certification = "NC-17"

	m2, err := client.GetMovie(ctx, 101, "en-US")
	if err != nil {
		t.Fatalf("GetMovie 2: %v", err)
	}
	if m2.Title != "Original Movie" || m2.OriginCountry[0] != "US" || m2.Genres[0].Name != "Drama" ||
		m2.ExternalIDs.IMDbID != "tt0000101" || m2.Credits.Cast[0].Name != "Actor One" ||
		m2.Images.Posters[0].FilePath != "/p1.jpg" || m2.ReleaseDates.Results[0].ReleaseDates[0].Certification != "PG-13" {
		t.Fatalf("cached MovieDetail was mutated: %+v", m2)
	}

	// Provider GetMetadata Countries slice isolation.
	meta1, err := p.GetMetadata(ctx, metadata.MetadataRequest{ContentType: "movie", Language: "en", ProviderIDs: map[string]string{"tmdb": "101"}})
	if err != nil {
		t.Fatalf("GetMetadata movie 1: %v", err)
	}
	meta1.Countries[0] = "ZZ"
	meta2, err := p.GetMetadata(ctx, metadata.MetadataRequest{ContentType: "movie", Language: "en", ProviderIDs: map[string]string{"tmdb": "101"}})
	if err != nil {
		t.Fatalf("GetMetadata movie 2: %v", err)
	}
	if len(meta2.Countries) != 1 || meta2.Countries[0] != "US" {
		t.Fatalf("GetMetadata Countries mutated to %v, want [US]", meta2.Countries)
	}

	// TV cache isolation.
	tv1, err := client.GetTV(ctx, 202, "en-US")
	if err != nil {
		t.Fatalf("GetTV 1: %v", err)
	}
	tv1.Name = "Mutated"
	tv1.OriginCountry[0] = "XX"
	tv1.Seasons[0].Name = "Mutated"
	tv1.Credits.Cast[0].Name = "Mutated"

	tv2, err := client.GetTV(ctx, 202, "en-US")
	if err != nil {
		t.Fatalf("GetTV 2: %v", err)
	}
	if tv2.Name != "Original Show" || tv2.OriginCountry[0] != "GB" || tv2.Seasons[0].Name != "Season 1" || tv2.Credits.Cast[0].Name != "TV Actor" {
		t.Fatalf("cached TVDetail was mutated: %+v", tv2)
	}

	// Season cache isolation (including nested episode slices).
	s1, err := client.GetSeason(ctx, 202, 1, "en-US")
	if err != nil {
		t.Fatalf("GetSeason 1: %v", err)
	}
	s1.Name = "Mutated"
	s1.ExternalIDs.TVDBID = 123
	s1.Episodes[0].Name = "Mutated"
	s1.Episodes[0].Crew[0].Name = "Mutated"
	s1.Episodes[0].GuestStars[0].Name = "Mutated"

	s2, err := client.GetSeason(ctx, 202, 1, "en-US")
	if err != nil {
		t.Fatalf("GetSeason 2: %v", err)
	}
	if s2.Name != "Season 1" || s2.ExternalIDs.TVDBID != 999 || s2.Episodes[0].Name != "Pilot" ||
		s2.Episodes[0].Crew[0].Name != "Director" || s2.Episodes[0].GuestStars[0].Name != "Guest" {
		t.Fatalf("cached SeasonDetail was mutated: %+v", s2)
	}

	// Coalesced concurrent callers also receive independent deep copies.
	client.movieCache.clear()
	var wg sync.WaitGroup
	results := make([]*MovieDetail, 4)
	errs := make([]error, 4)
	start := make(chan struct{})
	for i := range results {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			m, err := client.GetMovie(ctx, 101, "en-US")
			if err == nil {
				// Mutate concurrently under -race to verify isolation.
				m.Title = "Caller Mutated"
				m.OriginCountry[0] = "ZZ"
			}
			results[idx] = m
			errs[idx] = err
		}(i)
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("coalesced GetMovie[%d]: %v", i, err)
		}
		if results[i] == nil {
			t.Fatalf("coalesced GetMovie[%d] = nil", i)
		}
	}
	mAfter, err := client.GetMovie(ctx, 101, "en-US")
	if err != nil {
		t.Fatalf("GetMovie after coalesced mutations: %v", err)
	}
	if mAfter.Title != "Original Movie" || mAfter.OriginCountry[0] != "US" {
		t.Fatalf("cached MovieDetail mutated by coalesced caller: %+v", mAfter)
	}
}

func TestShortDeadlineDetailMissDoesNotReserveRateSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := newKeyedTestClient("https://example.test")
		client.httpClient.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path != "/search/movie" {
				t.Errorf("unexpected request for %s", req.URL.Path)
			}
			body := `{"page":1,"total_pages":1,"results":[{"id":1,"title":"Movie 1"}]}`
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		client.limiter = rate.NewLimiter(2, 1)
		if !client.limiter.Allow() {
			t.Fatal("expected initial burst token")
		}

		// Keep the worker alive so caller cancellation cannot release a
		// reservation after the worker has already taken the next slot.
		deadline := time.Now().Add(25 * time.Millisecond)
		err := client.waitRateLimit(t.Context(), func() (time.Time, bool) { return deadline, true })
		var rejected *waitDeadlineError
		if !errors.As(err, &rejected) || !rejected.deadline.Equal(deadline) || !time.Now().Before(deadline) {
			t.Fatalf("expected an immediate rejection at the waiter's deadline, got %v", err)
		}
		short, cancel := context.WithDeadline(t.Context(), deadline)
		defer cancel()
		if _, err := client.GetMovie(short, 1, "en-US"); err == nil || short.Err() != nil {
			t.Fatalf("detail miss should reject before caller timeout: err=%v, caller=%v", err, short.Err())
		}

		// Search can use the next slot at 500 ms, but not the one at 1 s.
		search, cancelSearch := context.WithTimeout(t.Context(), 800*time.Millisecond)
		defer cancelSearch()
		results, _, err := client.SearchMovie(search, "Movie 1", 0, "en-US")
		if err != nil || len(results) != 1 || results[0].ID != 1 {
			t.Fatalf("search after short deadline: %+v, %v", results, err)
		}
	})
}

func TestSetBaseURLDuringDetailFetch(t *testing.T) {
	t.Parallel()
	started, release := make(chan struct{}), make(chan struct{})
	client := newKeyedTestClient("https://old.example")
	client.httpClient.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "old.example" {
			close(started)
			select {
			case <-release:
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		}
		body := `{"id":101,"title":"` + req.URL.Host + `"}`
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})

	var old *MovieDetail
	var oldErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		old, oldErr = client.GetMovie(t.Context(), 101, "en-US")
	}()
	waitSignal(t, started, "old fetch to reach the transport")
	client.SetBaseURL("https://new.example")
	close(release)
	waitSignal(t, done, "old fetch to finish after the switch")
	if oldErr != nil || old == nil || old.Title != "old.example" {
		t.Fatalf("original waiter got %+v, %v", old, oldErr)
	}

	got, err := client.GetMovie(t.Context(), 101, "en-US")
	if err != nil || got == nil || got.Title != "new.example" {
		t.Fatalf("old fetch populated the new cache: %+v, %v", got, err)
	}
}

func TestProviderPhasesShareSingleTMDBFetchPerItem(t *testing.T) {
	t.Parallel()

	var (
		movieCalls atomic.Int32
		tvCalls    atomic.Int32
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/configuration":
			_, _ = w.Write([]byte(`{"images":{"secure_base_url":"https://image.tmdb.org/t/p/"}}`))
		case "/movie/550":
			movieCalls.Add(1)
			_ = json.NewEncoder(w).Encode(MovieDetail{
				ID:          550,
				Title:       "Example Movie",
				ReleaseDate: "1999-10-15",
				PosterPath:  "/poster.jpg",
				Images:      &ImageSet{Posters: []Image{{FilePath: "/poster.jpg", Width: 1000, Height: 1500}}},
			})
		case "/tv/1399":
			tvCalls.Add(1)
			_ = json.NewEncoder(w).Encode(TVDetail{
				ID:           1399,
				Name:         "Example Show",
				FirstAirDate: "2011-04-17",
				PosterPath:   "/tv.jpg",
				Seasons:      []SeasonSummary{{SeasonNumber: 1, Name: "Season 1", EpisodeCount: 10}},
				Images:       &ImageSet{Posters: []Image{{FilePath: "/tv.jpg", Width: 1000, Height: 1500}}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	p := NewProviderWithClient(newKeyedTestClient(server.URL))
	ctx := context.Background()

	// Movie: Search (by ID) + GetMetadata + GetImages share 1 HTTP call.
	if _, err := p.Search(ctx, metadata.SearchQuery{ContentType: "movie", Language: "en", ProviderIDs: map[string]string{"tmdb": "550"}}); err != nil {
		t.Fatalf("movie Search: %v", err)
	}
	if _, err := p.GetMetadata(ctx, metadata.MetadataRequest{ContentType: "movie", Language: "en", ProviderIDs: map[string]string{"tmdb": "550"}}); err != nil {
		t.Fatalf("movie GetMetadata: %v", err)
	}
	if _, err := p.GetImages(ctx, metadata.ImageRequest{ContentType: "movie", Language: "en", ProviderIDs: map[string]string{"tmdb": "550"}}); err != nil {
		t.Fatalf("movie GetImages: %v", err)
	}
	if got := movieCalls.Load(); got != 1 {
		t.Fatalf("movie HTTP calls = %d, want 1 across Search + GetMetadata + GetImages", got)
	}

	// Series: Search (by ID) + GetMetadata + concurrent GetImages & GetSeasons share 1 HTTP call.
	if _, err := p.Search(ctx, metadata.SearchQuery{ContentType: "series", Language: "en", ProviderIDs: map[string]string{"tmdb": "1399"}}); err != nil {
		t.Fatalf("tv Search: %v", err)
	}
	if _, err := p.GetMetadata(ctx, metadata.MetadataRequest{ContentType: "series", Language: "en", ProviderIDs: map[string]string{"tmdb": "1399"}}); err != nil {
		t.Fatalf("tv GetMetadata: %v", err)
	}
	var (
		wg         sync.WaitGroup
		images     []metadata.RemoteImage
		imagesErr  error
		seasons    []metadata.SeasonResult
		seasonsErr error
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		images, imagesErr = p.GetImages(ctx, metadata.ImageRequest{ContentType: "series", Language: "en", ProviderIDs: map[string]string{"tmdb": "1399"}})
	}()
	go func() {
		defer wg.Done()
		seasons, seasonsErr = p.GetSeasons(ctx, metadata.SeasonsRequest{Language: "en", ProviderIDs: map[string]string{"tmdb": "1399"}})
	}()
	wg.Wait()
	if imagesErr != nil {
		t.Fatalf("tv GetImages: %v", imagesErr)
	}
	if seasonsErr != nil {
		t.Fatalf("tv GetSeasons: %v", seasonsErr)
	}
	if len(images) == 0 || images[0].URL != "/tv.jpg" {
		t.Fatalf("tv GetImages = %+v, want poster /tv.jpg", images)
	}
	if len(seasons) != 1 || seasons[0].SeasonNumber != 1 || seasons[0].Title != "Season 1" {
		t.Fatalf("tv GetSeasons = %+v, want Season 1", seasons)
	}
	if got := tvCalls.Load(); got != 1 {
		t.Fatalf("tv HTTP calls = %d, want 1 across Search + GetMetadata + GetImages + GetSeasons", got)
	}
}
