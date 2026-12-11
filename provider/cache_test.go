package provider

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-plugin-tmdb/metadata"
)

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

func TestClientCachesMovieTVAndSeasonResponses(t *testing.T) {
	t.Parallel()

	var (
		movieCalls  atomic.Int32
		tvCalls     atomic.Int32
		seasonCalls atomic.Int32
		failNext    atomic.Bool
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
			_ = json.NewEncoder(w).Encode(SeasonDetail{ID: 303, SeasonNumber: 1, Name: "Season 1"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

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

	// SetBaseURL clears cached entries.
	client.SetBaseURL(server.URL)
	if _, err := client.GetTV(context.Background(), 202, "en-US"); err != nil {
		t.Fatalf("GetTV after SetBaseURL: %v", err)
	}
	if tvCalls.Load() != 2 {
		t.Fatalf("tvCalls after SetBaseURL = %d, want 2", tvCalls.Load())
	}
}

func TestResponseCacheCoalescesInflightAndHandlesCancellation(t *testing.T) {
	t.Parallel()

	t.Run("concurrent callers share one fetch", func(t *testing.T) {
		t.Parallel()
		cache := newResponseCache[string, int](5*time.Minute, 16)
		started := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int32

		const callers = 8
		var wg sync.WaitGroup
		errs := make(chan error, callers)
		for range callers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				v, err := cache.getOrFetch(context.Background(), "k", func(context.Context) (int, error) {
					if calls.Add(1) == 1 {
						close(started)
					}
					<-release
					return 42, nil
				})
				if err != nil {
					errs <- err
				} else if v != 42 {
					errs <- errors.New("wrong value")
				}
			}()
		}

		<-started
		// Wait until every caller has joined the inflight call.
		for {
			cache.mu.Lock()
			c := cache.inflight["k"]
			w := 0
			if c != nil {
				w = c.waiters
			}
			cache.mu.Unlock()
			if w == callers {
				break
			}
			time.Sleep(time.Millisecond)
		}
		close(release)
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
		cache := newResponseCache[string, string](5*time.Minute, 16)
		started := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int32

		ctxA, cancelA := context.WithCancel(context.Background())
		defer cancelA()

		errA := make(chan error, 1)
		go func() {
			_, err := cache.getOrFetch(ctxA, "shared", func(fetchCtx context.Context) (string, error) {
				calls.Add(1)
				close(started)
				select {
				case <-release:
					return "ok", nil
				case <-fetchCtx.Done():
					return "", fetchCtx.Err()
				}
			})
			errA <- err
		}()

		<-started
		resB := make(chan string, 1)
		errB := make(chan error, 1)
		go func() {
			v, err := cache.getOrFetch(context.Background(), "shared", func(context.Context) (string, error) {
				calls.Add(1)
				return "unexpected", nil
			})
			resB <- v
			errB <- err
		}()

		for {
			cache.mu.Lock()
			c := cache.inflight["shared"]
			w := 0
			if c != nil {
				w = c.waiters
			}
			cache.mu.Unlock()
			if w == 2 {
				break
			}
			time.Sleep(time.Millisecond)
		}

		cancelA()
		if err := <-errA; !errors.Is(err, context.Canceled) {
			t.Fatalf("caller A error = %v, want context.Canceled", err)
		}

		close(release)
		if err := <-errB; err != nil {
			t.Fatalf("caller B error = %v, want nil", err)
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
		cache := newResponseCache[string, string](5*time.Minute, 16)
		started := make(chan struct{})
		fetchCanceled := make(chan struct{})

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := cache.getOrFetch(ctx, "sole", func(fetchCtx context.Context) (string, error) {
				close(started)
				<-fetchCtx.Done()
				close(fetchCanceled)
				return "", fetchCtx.Err()
			})
			done <- err
		}()

		<-started
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("caller error = %v, want context.Canceled", err)
		}
		<-fetchCanceled
	})

	t.Run("evicts oldest entry when cap is reached", func(t *testing.T) {
		t.Parallel()
		cache := newResponseCache[int, int](5*time.Minute, 2)
		now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
		cache.now = func() time.Time { return now }

		for i := 1; i <= 3; i++ {
			now = now.Add(time.Second)
			if _, err := cache.getOrFetch(context.Background(), i, func(context.Context) (int, error) {
				return i * 10, nil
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
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = p.GetImages(ctx, metadata.ImageRequest{ContentType: "series", Language: "en", ProviderIDs: map[string]string{"tmdb": "1399"}})
	}()
	go func() {
		defer wg.Done()
		_, _ = p.GetSeasons(ctx, metadata.SeasonsRequest{Language: "en", ProviderIDs: map[string]string{"tmdb": "1399"}})
	}()
	wg.Wait()
	if got := tvCalls.Load(); got != 1 {
		t.Fatalf("tv HTTP calls = %d, want 1 across Search + GetMetadata + GetImages + GetSeasons", got)
	}
}
