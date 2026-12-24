package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"
)

const (
	defaultBaseURL           = "https://api.themoviedb.org/3"
	defaultAPIKey            = "9c18082d4985d4a204bc88af823a6353"
	maxRetries               = 3
	maxResponseBody          = 16 << 20 // 16 MiB, room for a season of thousands of episodes
	maxErrorBody             = 1 << 20  // 1 MiB
	responseCacheTTL         = 5 * time.Minute
	movieCacheMaxEntries     = 2048
	movieCacheMaxBytes       = 32 << 20 // 32 MiB
	tvCacheMaxEntries        = 512
	tvCacheMaxBytes          = 16 << 20 // 16 MiB
	seasonCacheMaxEntries    = 512
	seasonCacheMaxBytes      = 16 << 20 // 16 MiB
	seasonCacheMaxEntryBytes = 2 << 20  // 2 MiB; skip caching giant seasons
	groupCacheTTL            = 10 * time.Minute
	groupCacheMaxEntries     = 64
	// A single group can span every season. Allow one full response within the total budget.
	groupCacheMaxBytes = maxResponseBody
	httpMaxIdleConns   = 128
	httpMaxIdlePerHost = 64
)

// errResponseTooLarge reports a successful response larger than
// maxResponseBody. TMDB returns every episode of a season in one response, so
// a series filed as one long season is the first to reach it.
var errResponseTooLarge = errors.New("tmdb: response too large")

// httpStatusError is a 4xx answer from TMDB. Message is TMDB's
// status_message, empty when the body carried none.
type httpStatusError struct {
	StatusCode int
	Message    string
}

func (e *httpStatusError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("tmdb: HTTP %d: %s", e.StatusCode, e.Message)
	}
	return fmt.Sprintf("tmdb: HTTP %d", e.StatusCode)
}

// isNotFound reports whether err is TMDB answering 404.
func isNotFound(err error) bool {
	var statusErr *httpStatusError
	return errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusNotFound
}

// Client is an HTTP client for the TMDB v3 API.
type Client struct {
	httpClient  *http.Client
	apiKey      string
	baseURLMu   sync.RWMutex // guards baseURL and serializes SetBaseURL with cache registration
	baseURL     string
	imageBase   atomic.Pointer[string] // cached from /configuration
	limiter     *rate.Limiter
	configMu    sync.Mutex // serialises /configuration fetches
	movieCache  *responseCache[movieCacheKey, *MovieDetail]
	tvCache     *responseCache[tvCacheKey, *TVDetail]
	groupCache  *responseCache[groupCacheKey, *episodeLayout]
	seasonCache *responseCache[seasonCacheKey, *SeasonDetail]
}

type movieCacheKey struct {
	id   int
	lang string
}

type tvCacheKey struct {
	id   int
	lang string
}

type seasonCacheKey struct {
	tvID         int
	seasonNumber int
	lang         string
}

func newHTTPClient() *http.Client {
	return newHTTPClientFrom(http.DefaultTransport)
}

func newHTTPClientFrom(base http.RoundTripper) *http.Client {
	transport := base
	if tr, ok := base.(*http.Transport); ok && tr != nil {
		cloned := tr.Clone()
		cloned.MaxIdleConns = httpMaxIdleConns
		cloned.MaxIdleConnsPerHost = httpMaxIdlePerHost
		transport = cloned
	}
	return &http.Client{
		Timeout:   30 * time.Second,
		Transport: transport,
	}
}

// NewClient creates a TMDB API client with the given rate limit (requests per
// second). It uses the built-in project API key.
func NewClient(rateLimit int) *Client {
	c := &Client{
		httpClient: newHTTPClient(),
		apiKey:     defaultAPIKey,
		baseURL:    defaultBaseURL,
		limiter:    rate.NewLimiter(rate.Limit(rateLimit), rateLimit),
	}
	c.movieCache = newResponseCache[movieCacheKey, *MovieDetail](responseCacheTTL, movieCacheMaxEntries, movieCacheMaxBytes, 0, &c.baseURLMu)
	c.tvCache = newResponseCache[tvCacheKey, *TVDetail](responseCacheTTL, tvCacheMaxEntries, tvCacheMaxBytes, 0, &c.baseURLMu)
	c.groupCache = newResponseCache[groupCacheKey, *episodeLayout](groupCacheTTL, groupCacheMaxEntries, groupCacheMaxBytes, 0, &c.baseURLMu)
	c.seasonCache = newResponseCache[seasonCacheKey, *SeasonDetail](responseCacheTTL, seasonCacheMaxEntries, seasonCacheMaxBytes, seasonCacheMaxEntryBytes, &c.baseURLMu)
	return c
}

// SetBaseURL overrides the API base URL. Used for testing.
func (c *Client) SetBaseURL(url string) {
	c.baseURLMu.Lock()
	defer c.baseURLMu.Unlock()
	c.baseURL = url
	c.movieCache.clear()
	c.tvCache.clear()
	c.seasonCache.clear()
	c.groupCache.clear()
}

func (c *Client) currentBaseURL() string {
	c.baseURLMu.RLock()
	baseURL := c.baseURL
	c.baseURLMu.RUnlock()
	return baseURL
}

// ImageURL builds a full image URL from a TMDB file_path and size.
// Returns empty string if path is empty.
func (c *Client) ImageURL(path, size string) string {
	if path == "" {
		return ""
	}
	return c.imageBaseURL() + size + path
}

// imageBaseURL returns the cached image base URL, or "" before the first
// successful loadConfiguration. Concurrent metadata requests read it while
// another request may be storing it, so it is held in an atomic pointer.
func (c *Client) imageBaseURL() string {
	if base := c.imageBase.Load(); base != nil {
		return *base
	}
	return ""
}

// loadConfiguration fetches /configuration and caches the image base URL.
// Safe to call multiple times. Successful loads are cached, but transient
// failures are retried so one canceled request does not poison the process.
func (c *Client) loadConfiguration(ctx context.Context) error {
	if c.imageBaseURL() != "" {
		return nil
	}

	c.configMu.Lock()
	defer c.configMu.Unlock()

	if c.imageBaseURL() != "" {
		return nil
	}

	var cfg configResponse
	if err := c.doGet(ctx, "/configuration", &cfg); err != nil {
		return err
	}
	base := cfg.Images.SecureBaseURL
	c.imageBase.Store(&base)
	return nil
}

// doGet executes a GET request against the TMDB API with rate limiting,
// exponential backoff on 5xx/429, and JSON decoding into dest.
func (c *Client) doGet(ctx context.Context, path string, dest any) error {
	_, err := c.doGetWithOptions(ctx, c.currentBaseURL(), nil, path, dest)
	return err
}

func (c *Client) waitRateLimit(ctx context.Context, waitDeadline func() (time.Time, bool)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if waitDeadline == nil {
		return c.limiter.Wait(ctx)
	}
	usedDeadline, hasDeadline := waitDeadline()
	if !hasDeadline {
		return c.limiter.Wait(ctx)
	}
	waitCtx, cancel := context.WithDeadline(ctx, usedDeadline)
	defer cancel()
	if err := c.limiter.Wait(waitCtx); err != nil {
		if ctx.Err() == nil {
			return &waitDeadlineError{deadline: usedDeadline, err: err}
		}
		return err
	}
	return nil
}

func (c *Client) doGetWithOptions(
	ctx context.Context,
	baseURL string,
	waitDeadline func() (time.Time, bool),
	path string,
	dest any,
) (int, error) {
	if err := c.waitRateLimit(ctx, waitDeadline); err != nil {
		return 0, err
	}

	// Append api_key query parameter for TMDB v3 authentication.
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	reqURL := baseURL + path + sep + "api_key=" + url.QueryEscape(c.apiKey)

	for attempt := 0; attempt <= maxRetries; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
		if err != nil {
			return 0, fmt.Errorf("tmdb: create request: %w", redactURLError(err, c.apiKey))
		}
		req.Header.Set("Accept", "application/json")

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return 0, fmt.Errorf("tmdb: request failed: %w", redactURLError(err, c.apiKey))
		}

		// 429 Too Many Requests — respect Retry-After header.
		if resp.StatusCode == http.StatusTooManyRequests {
			resp.Body.Close()
			if attempt < maxRetries {
				backoff := retryAfterOrDefault(resp, attempt)
				select {
				case <-time.After(backoff):
				case <-ctx.Done():
					return 0, ctx.Err()
				}
				continue
			}
			return 0, fmt.Errorf("tmdb: rate limited after %d retries", maxRetries)
		}

		// 5xx — retry with exponential backoff.
		if resp.StatusCode >= 500 {
			resp.Body.Close()
			if attempt < maxRetries {
				backoff := time.Duration(1<<attempt) * time.Second
				select {
				case <-time.After(backoff):
				case <-ctx.Done():
					return 0, ctx.Err()
				}
				continue
			}
			return 0, fmt.Errorf("tmdb: server error %d after %d retries", resp.StatusCode, maxRetries)
		}

		// 4xx — client error, no retry.
		if resp.StatusCode >= 400 {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
			resp.Body.Close()
			statusErr := &httpStatusError{StatusCode: resp.StatusCode}
			var apiErr apiError
			if err := json.Unmarshal(body, &apiErr); err == nil {
				statusErr.Message = apiErr.StatusMessage
			}
			return 0, statusErr
		}

		// 2xx — decode response.
		// Reading one byte past the cap tells an oversized body apart from
		// one that ends exactly at it, so it is never decoded truncated.
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBody+1))
		resp.Body.Close()
		if readErr != nil {
			return 0, fmt.Errorf("tmdb: read response: %w", readErr)
		}
		if len(body) > maxResponseBody {
			return 0, fmt.Errorf("%w: over %d MiB", errResponseTooLarge, maxResponseBody>>20)
		}
		if err := json.Unmarshal(body, dest); err != nil {
			return 0, fmt.Errorf("tmdb: decode response: %w", err)
		}
		return len(body), nil
	}
	return 0, fmt.Errorf("tmdb: max retries exceeded")
}

// redactURLError returns err with the api_key value masked and the fragment
// removed in every requested URL it names. TMDB v3 authenticates with an
// api_key query parameter, and net/http reports request failures as a
// *url.Error whose text includes the full URL. The other query parameters
// stay, so a failed search still names its title, year, and page. The Op and
// the underlying cause are kept, so errors.Is and errors.As still reach
// context.Canceled, *net.OpError, and the rest of the transport chain.
//
// err is expected to come straight from net/http, which returns a *url.Error
// itself rather than wrapped. Any other error, including the cause below a
// *url.Error, passes through unless its text contains apiKey. Then it is
// replaced by a plain error with the key masked; net/http's error for a
// redirect Location header it cannot parse quotes the header that way.
func redactURLError(err error, apiKey string) error {
	urlErr, ok := err.(*url.Error) //nolint:errorlint // net/http returns *url.Error unwrapped
	if !ok {
		return maskAPIKey(err, apiKey)
	}
	return &url.Error{
		Op:  urlErr.Op,
		URL: redactURL(urlErr.URL, apiKey),
		// net/http never nests a *url.Error today; this is defensive.
		Err: redactURLError(urlErr.Err, apiKey),
	}
}

// maskAPIKey returns err unchanged unless its text contains apiKey, in which
// case it returns a plain error with each occurrence replaced by REDACTED.
func maskAPIKey(err error, apiKey string) error {
	if err == nil || apiKey == "" {
		return err
	}
	message := err.Error()
	masked := maskAPIKeyText(message, apiKey)
	if masked == message {
		return err
	}
	return errors.New(masked)
}

// maskAPIKeyText replaces each raw or query-escaped occurrence of apiKey in
// text with REDACTED.
func maskAPIKeyText(text, apiKey string) string {
	if apiKey == "" {
		return text
	}
	masked := strings.ReplaceAll(text, apiKey, "REDACTED")
	if escaped := url.QueryEscape(apiKey); escaped != apiKey {
		masked = strings.ReplaceAll(masked, escaped, "REDACTED")
	}
	return masked
}

// redactURL drops rawURL's fragment, replaces the value of every api_key
// query parameter with REDACTED, and masks any other occurrence of apiKey. It
// works on the raw text so that a URL net/http could not parse is redacted
// the same way.
func redactURL(rawURL, apiKey string) string {
	if i := strings.IndexByte(rawURL, '#'); i >= 0 {
		rawURL = rawURL[:i]
	}
	if base, query, ok := strings.Cut(rawURL, "?"); ok {
		params := strings.Split(query, "&")
		for i, param := range params {
			if isAPIKeyParam(param) {
				params[i] = "api_key=REDACTED"
			}
		}
		rawURL = base + "?" + strings.Join(params, "&")
	}
	return maskAPIKeyText(rawURL, apiKey)
}

// isAPIKeyParam reports whether a raw name=value query parameter is named
// api_key, matching percent-encoded spellings such as %61pi_key too.
func isAPIKeyParam(param string) bool {
	name, _, _ := strings.Cut(param, "=")
	if decoded, err := url.QueryUnescape(name); err == nil {
		name = decoded
	}
	return name == "api_key"
}

// retryAfterOrDefault parses the Retry-After header (seconds) or falls back
// to exponential backoff.
func retryAfterOrDefault(resp *http.Response, attempt int) time.Duration {
	if val := resp.Header.Get("Retry-After"); val != "" {
		if secs, err := strconv.Atoi(val); err == nil && secs > 0 {
			return time.Duration(secs) * time.Second
		}
	}
	return time.Duration(1<<attempt) * time.Second
}

const maxTrendingResults = 100

func normalizeCollectionPreset(preset, mediaType, timeWindow string) (string, string, string, string, error) {
	switch preset {
	case "trending":
		switch mediaType {
		case "all", "movie", "tv":
		default:
			return "", "", "", "", fmt.Errorf("tmdb: invalid media type for preset %q: %q", preset, mediaType)
		}
		switch timeWindow {
		case "day", "week":
		default:
			return "", "", "", "", fmt.Errorf("tmdb: invalid time window for preset %q: %q", preset, timeWindow)
		}
		return preset, mediaType, timeWindow, fmt.Sprintf("/trending/%s/%s", mediaType, timeWindow), nil
	case "popular", "top_rated":
		switch mediaType {
		case "movie":
			return preset, mediaType, "", fmt.Sprintf("/movie/%s", preset), nil
		case "tv":
			return preset, mediaType, "", fmt.Sprintf("/tv/%s", preset), nil
		default:
			return "", "", "", "", fmt.Errorf("tmdb: invalid media type for preset %q: %q", preset, mediaType)
		}
	case "now_playing", "upcoming":
		if mediaType != "movie" {
			return "", "", "", "", fmt.Errorf("tmdb: preset %q requires media type %q", preset, "movie")
		}
		return preset, mediaType, "", fmt.Sprintf("/movie/%s", preset), nil
	case "airing_today", "on_the_air":
		if mediaType != "tv" {
			return "", "", "", "", fmt.Errorf("tmdb: preset %q requires media type %q", preset, "tv")
		}
		return preset, mediaType, "", fmt.Sprintf("/tv/%s", preset), nil
	default:
		return "", "", "", "", fmt.Errorf("tmdb: invalid preset: %q", preset)
	}
}

// GetTrending fetches trending items from TMDB with pagination.
// mediaType is "all", "movie", or "tv". timeWindow is "day" or "week".
// limit controls max results returned; 0 or negative defaults to 20, capped at maxTrendingResults.
func (c *Client) GetTrending(ctx context.Context, mediaType, timeWindow string, limit int) ([]TrendingResult, error) {
	switch mediaType {
	case "all", "movie", "tv":
	default:
		return nil, fmt.Errorf("tmdb: invalid media type: %q", mediaType)
	}
	switch timeWindow {
	case "day", "week":
	default:
		return nil, fmt.Errorf("tmdb: invalid time window: %q", timeWindow)
	}

	if limit <= 0 {
		limit = 20
	}
	if limit > maxTrendingResults {
		limit = maxTrendingResults
	}

	basePath := fmt.Sprintf("/trending/%s/%s", mediaType, timeWindow)
	var all []TrendingResult

	for page := 1; len(all) < limit; page++ {
		path := fmt.Sprintf("%s?page=%d", basePath, page)
		var resp paginatedResponse[TrendingResult]
		if err := c.doGet(ctx, path, &resp); err != nil {
			return nil, err
		}
		all = append(all, resp.Results...)
		if page >= resp.TotalPages {
			break
		}
	}

	if len(all) > limit {
		all = all[:limit]
	}
	return all, nil
}

// GetCollectionPreset fetches a normalized preset collection from TMDB.
func (c *Client) GetCollectionPreset(ctx context.Context, preset, mediaType, timeWindow string, limit int) ([]CollectionResult, error) {
	_, normalizedMediaType, _, basePath, err := normalizeCollectionPreset(preset, mediaType, timeWindow)
	if err != nil {
		return nil, err
	}

	if limit <= 0 {
		limit = 20
	}
	if limit > maxTrendingResults {
		limit = maxTrendingResults
	}

	results := make([]CollectionResult, 0, limit)
	for page := 1; len(results) < limit; page++ {
		path := fmt.Sprintf("%s?page=%d", basePath, page)
		done := false

		switch preset {
		case "trending":
			var resp paginatedResponse[TrendingResult]
			if err := c.doGet(ctx, path, &resp); err != nil {
				return nil, err
			}
			for _, item := range resp.Results {
				title := item.Title
				if title == "" {
					title = item.Name
				}
				results = append(results, CollectionResult{
					ID:        item.ID,
					MediaType: item.MediaType,
					Title:     title,
				})
			}
			if page >= resp.TotalPages {
				done = true
			}
		case "popular", "top_rated", "now_playing", "upcoming":
			if normalizedMediaType == "tv" {
				var resp paginatedResponse[TVResult]
				if err := c.doGet(ctx, path, &resp); err != nil {
					return nil, err
				}
				for _, item := range resp.Results {
					results = append(results, CollectionResult{
						ID:        item.ID,
						MediaType: "tv",
						Title:     item.Name,
					})
				}
				if page >= resp.TotalPages {
					done = true
				}
				if done {
					break
				}
				continue
			}

			var resp paginatedResponse[MovieResult]
			if err := c.doGet(ctx, path, &resp); err != nil {
				return nil, err
			}
			for _, item := range resp.Results {
				results = append(results, CollectionResult{
					ID:        item.ID,
					MediaType: "movie",
					Title:     item.Title,
				})
			}
			if page >= resp.TotalPages {
				done = true
			}
		case "airing_today", "on_the_air":
			var resp paginatedResponse[TVResult]
			if err := c.doGet(ctx, path, &resp); err != nil {
				return nil, err
			}
			for _, item := range resp.Results {
				results = append(results, CollectionResult{
					ID:        item.ID,
					MediaType: "tv",
					Title:     item.Name,
				})
			}
			if page >= resp.TotalPages {
				done = true
			}
		default:
			return nil, fmt.Errorf("tmdb: invalid preset: %q", preset)
		}
		if done {
			break
		}
	}

	if len(results) > limit {
		results = results[:limit]
	}
	return results, nil
}

// SearchMovie searches TMDB for movies matching the query. It returns the
// first page and whether that page holds every result.
func (c *Client) SearchMovie(ctx context.Context, query string, year int, language string) ([]MovieResult, bool, error) {
	path := "/search/movie?query=" + url.QueryEscape(query) + "&language=" + url.QueryEscape(language)
	if year > 0 {
		path += "&year=" + strconv.Itoa(year)
	}
	var resp paginatedResponse[MovieResult]
	if err := c.doGet(ctx, path, &resp); err != nil {
		return nil, false, err
	}
	return resp.Results, resp.TotalPages <= 1, nil
}

// SearchTV searches TMDB for TV shows matching the query. It returns the
// first page and whether that page holds every result.
func (c *Client) SearchTV(ctx context.Context, query string, year int, language string) ([]TVResult, bool, error) {
	path := "/search/tv?query=" + url.QueryEscape(query) + "&language=" + url.QueryEscape(language)
	if year > 0 {
		path += "&first_air_date_year=" + strconv.Itoa(year)
	}
	var resp paginatedResponse[TVResult]
	if err := c.doGet(ctx, path, &resp); err != nil {
		return nil, false, err
	}
	return resp.Results, resp.TotalPages <= 1, nil
}

// FindByExternalID looks up a TMDB entity by an external ID (e.g. IMDb,
// TVDB). The source parameter must be one of: "imdb_id", "tvdb_id".
func (c *Client) FindByExternalID(ctx context.Context, externalID, source string) (*FindResponse, error) {
	path := "/find/" + url.PathEscape(externalID) + "?external_source=" + url.QueryEscape(source)
	var resp FindResponse
	if err := c.doGet(ctx, path, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// GetMovie fetches full movie details with credits, external IDs, images,
// keywords, release dates, title translations, and videos appended in a single
// API call.
// The lang parameter is an ISO 639-1 code (e.g. "en", "ja") passed as
// ?language= to get localized metadata. Images and videos fall back to
// English and language-less entries because TMDB only returns those matching
// the request language by default.
func (c *Client) GetMovie(ctx context.Context, id int, lang string) (*MovieDetail, error) {
	key := movieCacheKey{id: id, lang: lang}
	path := fmt.Sprintf("/movie/%d?append_to_response=credits,external_ids,images,keywords,release_dates,alternative_titles,translations,videos&language=%s&include_image_language=%s&include_video_language=%s,en,null",
		id, url.QueryEscape(lang), url.QueryEscape(tmdbImageLanguages(lang)), url.QueryEscape(lang))
	movie, err := c.movieCache.getOrFetch(ctx, key, func() cacheFetchFunc[*MovieDetail] {
		baseURL := c.baseURL
		return func(fetchCtx context.Context, waitDeadline func() (time.Time, bool)) (*MovieDetail, int, error) {
			var movie struct {
				MovieDetail
				Success *bool `json:"success"`
			}
			size, err := c.doGetWithOptions(fetchCtx, baseURL, waitDeadline, path, &movie)
			if err != nil {
				return nil, 0, err
			}
			if strings.TrimSpace(movie.Title) == "" {
				movie.Title = movie.OriginalTitle
			}
			if (movie.Success != nil && !*movie.Success) || movie.ID <= 0 || movie.ID != id || strings.TrimSpace(movie.Title) == "" {
				return nil, 0, fmt.Errorf("tmdb: invalid movie detail response for %d", id)
			}
			return &movie.MovieDetail, size, nil
		}
	})
	if err != nil {
		return nil, err
	}
	return movie.clone(), nil
}

// GetTV fetches full TV show details with credits, external IDs, images,
// keywords, content ratings, title translations, and videos appended. Images
// use the same language fallback as GetMovie.
func (c *Client) GetTV(ctx context.Context, id int, lang string) (*TVDetail, error) {
	key := tvCacheKey{id: id, lang: lang}
	path := fmt.Sprintf("/tv/%d?append_to_response=credits,external_ids,images,keywords,content_ratings,alternative_titles,translations,videos&language=%s&include_image_language=%s&include_video_language=%s,en,null",
		id, url.QueryEscape(lang), url.QueryEscape(tmdbImageLanguages(lang)), url.QueryEscape(lang))
	tv, err := c.tvCache.getOrFetch(ctx, key, func() cacheFetchFunc[*TVDetail] {
		baseURL := c.baseURL
		return func(fetchCtx context.Context, waitDeadline func() (time.Time, bool)) (*TVDetail, int, error) {
			var tv struct {
				TVDetail
				Success *bool `json:"success"`
			}
			size, err := c.doGetWithOptions(fetchCtx, baseURL, waitDeadline, path, &tv)
			if err != nil {
				return nil, 0, err
			}
			if strings.TrimSpace(tv.Name) == "" {
				tv.Name = tv.OriginalName
			}
			if (tv.Success != nil && !*tv.Success) || tv.ID <= 0 || tv.ID != id || strings.TrimSpace(tv.Name) == "" {
				return nil, 0, fmt.Errorf("tmdb: invalid series detail response for %d", id)
			}
			return &tv.TVDetail, size, nil
		}
	})
	if err != nil {
		return nil, err
	}
	return tv.clone(), nil
}

// GetTVSeasonImages fetches every image attached to one exact TV season.
// include_image_language carries the requested language, English fallback,
// and language-neutral artwork in a single provider request.
func (c *Client) GetTVSeasonImages(ctx context.Context, tvID, seasonNumber int, lang string) (*ImageSet, error) {
	path := fmt.Sprintf("/tv/%d/season/%d/images?language=%s&include_image_language=%s",
		tvID, seasonNumber, url.QueryEscape(lang), url.QueryEscape(tmdbImageLanguages(lang)))
	var images ImageSet
	if err := c.doGet(ctx, path, &images); err != nil {
		return nil, err
	}
	return &images, nil
}

// GetPerson fetches full person details with external IDs appended.
func (c *Client) GetPerson(ctx context.Context, id int, lang string) (*PersonDetail, error) {
	path := fmt.Sprintf("/person/%d?append_to_response=external_ids&language=%s", id, url.QueryEscape(lang))
	var person PersonDetail
	if err := c.doGet(ctx, path, &person); err != nil {
		return nil, err
	}
	return &person, nil
}

// GetSeason fetches a TV season with all episodes inline.
func (c *Client) GetSeason(ctx context.Context, tvID, seasonNumber int, lang string) (*SeasonDetail, error) {
	key := seasonCacheKey{tvID: tvID, seasonNumber: seasonNumber, lang: lang}
	path := fmt.Sprintf("/tv/%d/season/%d?language=%s", tvID, seasonNumber, url.QueryEscape(lang))
	season, err := c.seasonCache.getOrFetch(ctx, key, func() cacheFetchFunc[*SeasonDetail] {
		baseURL := c.baseURL
		return func(fetchCtx context.Context, waitDeadline func() (time.Time, bool)) (*SeasonDetail, int, error) {
			var season struct {
				SeasonDetail
				Number   *int  `json:"season_number"`
				Success  *bool `json:"success"`
				Episodes []struct {
					EpisodeDetail
					Number *int `json:"season_number"`
				} `json:"episodes"`
			}
			size, err := c.doGetWithOptions(fetchCtx, baseURL, waitDeadline, path, &season)
			if err != nil {
				return nil, 0, err
			}
			if (season.Success != nil && !*season.Success) || season.ID <= 0 || season.Number == nil || *season.Number != seasonNumber || season.Episodes == nil {
				return nil, 0, fmt.Errorf("tmdb: invalid season detail response for %d", seasonNumber)
			}
			detail := season.SeasonDetail
			detail.SeasonNumber = seasonNumber
			detail.Episodes = make([]EpisodeDetail, len(season.Episodes))
			for i, episode := range season.Episodes {
				// Omitted coordinates inherit the enclosing season. An explicit
				// zero means specials and must match just like any other season.
				if episode.Number != nil && *episode.Number != seasonNumber {
					return nil, 0, fmt.Errorf("tmdb: episode %d belongs to season %d, requested %d", episode.ID, *episode.Number, seasonNumber)
				}
				episode.SeasonNumber = seasonNumber
				detail.Episodes[i] = episode.EpisodeDetail
			}
			return &detail, size, nil
		}
	})
	if err != nil {
		return nil, err
	}
	return season.clone(), nil
}

// GetEpisodeGroups lists the episode groups (alternative episode orders) of a
// TV series.
func (c *Client) GetEpisodeGroups(ctx context.Context, tvID int) (*EpisodeGroupList, error) {
	return c.episodeGroups(ctx, c.currentBaseURL(), nil, tvID)
}

func (c *Client) episodeGroups(ctx context.Context, base string, deadline func() (time.Time, bool), tvID int) (*EpisodeGroupList, error) {
	var groups EpisodeGroupList
	if _, err := c.doGetWithOptions(ctx, base, deadline, fmt.Sprintf("/tv/%d/episode_groups", tvID), &groups); err != nil {
		return nil, err
	}
	if (groups.Success != nil && !*groups.Success) || groups.ID != tvID || groups.Results == nil {
		return nil, fmt.Errorf("tmdb: invalid episode group list for %d", tvID)
	}
	return &groups, nil
}

type groupCacheKey struct {
	showID         int
	ordering, lang string
}

// Cache a validated layout per show so a rematch always checks ownership again.
func (c *Client) episodeGroup(ctx context.Context, showID int, ordering, lang string) (*episodeLayout, error) {
	if showID <= 0 {
		return nil, fmt.Errorf("tmdb: invalid series ID %d", showID)
	}
	key := groupCacheKey{showID, ordering, lang}
	return c.groupCache.getOrFetch(ctx, key, func() cacheFetchFunc[*episodeLayout] {
		base := c.baseURL
		return func(ctx context.Context, deadline func() (time.Time, bool)) (*episodeLayout, int, error) {
			return c.fetchEpisodeLayout(ctx, base, deadline, key)
		}
	})
}

func (c *Client) fetchEpisodeLayout(ctx context.Context, base string, deadline func() (time.Time, bool), key groupCacheKey) (*episodeLayout, int, error) {
	showID, ordering := key.showID, key.ordering
	path := fmt.Sprintf("/tv/episode_group/%s?language=%s", url.PathEscape(ordering), url.QueryEscape(key.lang))
	var detail EpisodeGroupDetail
	size, err := c.doGetWithOptions(ctx, base, deadline, path, &detail)
	if isNotFound(err) {
		return nil, 0, fmt.Errorf("%w %q", ErrUnknownOrdering, ordering)
	}
	if err != nil {
		return nil, 0, err
	}
	owned, err := detail.validate(showID, ordering)
	if err != nil {
		return nil, 0, err
	}
	if !owned {
		// Some groups omit show_id throughout. Confirm those against the show's list.
		list, err := c.episodeGroups(ctx, base, deadline, showID)
		if err != nil {
			return nil, 0, err
		}
		for _, g := range list.Results {
			if g.ID == ordering {
				owned = true
				break
			}
		}
		if !owned {
			return nil, 0, fmt.Errorf("%w %q: not an episode group of this show", ErrUnknownOrdering, ordering)
		}
	}
	return layoutEpisodeGroup(&detail), size, nil
}
