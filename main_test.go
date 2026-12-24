package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-tmdb/metadata"
	"github.com/Silo-Server/silo-plugin-tmdb/provider"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

func TestImageRecordMetadataIncludesArtworkTextSignal(t *testing.T) {
	includesText := false
	md := imageRecordMetadata(metadata.RemoteImage{
		Rating:       8.5,
		IncludesText: &includesText,
	})
	if md == nil {
		t.Fatal("imageRecordMetadata() = nil")
	}
	if got := md.GetFields()["rating"].GetNumberValue(); got != 8.5 {
		t.Fatalf("rating = %v, want 8.5", got)
	}
	includesTextField, ok := md.GetFields()["includes_text"]
	if !ok {
		t.Fatal("includes_text metadata is missing")
	}
	if includesTextField.GetBoolValue() {
		t.Fatal("includes_text = true, want false")
	}
}

func mustStruct(t *testing.T, value map[string]any) *structpb.Struct {
	t.Helper()

	result, err := structpb.NewStruct(value)
	if err != nil {
		t.Fatalf("structpb.NewStruct() returned error: %v", err)
	}
	return result
}

func metadataItemReleaseDate(t *testing.T, item *pluginv1.MetadataItem) string {
	t.Helper()

	field := item.ProtoReflect().Descriptor().Fields().ByName("release_date")
	if field == nil {
		t.Fatal("MetadataItem descriptor is missing release_date")
	}

	value := item.ProtoReflect().Get(field)
	if value.Interface() == nil {
		return ""
	}
	return value.String()
}

func TestResolveImageURL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		path    string
		variant string
		wantURL string
	}{
		// poster variants
		{name: "poster card", path: "tmdb://poster/poster.jpg", variant: "card", wantURL: "https://image.tmdb.org/t/p/w300/poster.jpg"},
		{name: "poster featured", path: "tmdb://poster/poster.jpg", variant: "featured", wantURL: "https://image.tmdb.org/t/p/w500/poster.jpg"},
		{name: "poster large", path: "tmdb://poster/poster.jpg", variant: "large", wantURL: "https://image.tmdb.org/t/p/w780/poster.jpg"},
		{name: "poster full", path: "tmdb://poster/poster.jpg", variant: "full", wantURL: "https://image.tmdb.org/t/p/w780/poster.jpg"},
		{name: "poster original", path: "tmdb://poster/poster.jpg", variant: "original", wantURL: "https://image.tmdb.org/t/p/original/poster.jpg"},
		{name: "poster empty variant", path: "tmdb://poster/poster.jpg", variant: "", wantURL: "https://image.tmdb.org/t/p/original/poster.jpg"},
		// backdrop variants
		{name: "backdrop featured", path: "tmdb://backdrop/backdrop.jpg", variant: "featured", wantURL: "https://image.tmdb.org/t/p/w1280/backdrop.jpg"},
		{name: "backdrop card", path: "tmdb://backdrop/backdrop.jpg", variant: "card", wantURL: "https://image.tmdb.org/t/p/w300/backdrop.jpg"},
		{name: "backdrop large", path: "tmdb://backdrop/backdrop.jpg", variant: "large", wantURL: "https://image.tmdb.org/t/p/w1280/backdrop.jpg"},
		// still variants
		{name: "still card", path: "tmdb://still/still.jpg", variant: "card", wantURL: "https://image.tmdb.org/t/p/w300/still.jpg"},
		{name: "still large", path: "tmdb://still/still.jpg", variant: "large", wantURL: "https://image.tmdb.org/t/p/original/still.jpg"},
		// logo variants
		{name: "logo featured", path: "tmdb://logo/logo.png", variant: "featured", wantURL: "https://image.tmdb.org/t/p/w500/logo.png"},
		{name: "logo large", path: "tmdb://logo/logo.png", variant: "large", wantURL: "https://image.tmdb.org/t/p/w500/logo.png"},
		// profile variants
		{name: "profile card", path: "tmdb://profile/person.jpg", variant: "card", wantURL: "https://image.tmdb.org/t/p/w185/person.jpg"},
		{name: "profile large", path: "tmdb://profile/person.jpg", variant: "large", wantURL: "https://image.tmdb.org/t/p/h632/person.jpg"},
		// empty path
		{name: "empty path", path: "", variant: "card", wantURL: ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Each sub-test gets its own mock server to avoid shared-state issues
			// with the client's sync.Once configuration cache.
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/configuration" {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"images": map[string]any{
							"secure_base_url": "https://image.tmdb.org/t/p/",
						},
					})
					return
				}
				t.Errorf("unexpected path: %s", r.URL.Path)
				http.NotFound(w, r)
			}))
			t.Cleanup(server.Close)

			client := provider.NewClient(1000)
			client.SetBaseURL(server.URL)
			p := provider.NewProviderWithClient(client)

			ms := &metadataServer{provider: p}

			resp, err := ms.ResolveImageURL(context.Background(), &pluginv1.ResolveImageURLRequest{
				Path:    tc.path,
				Variant: tc.variant,
			})
			if err != nil {
				t.Fatalf("ResolveImageURL() error = %v", err)
			}
			if resp.GetUrl() != tc.wantURL {
				t.Fatalf("URL = %q, want %q", resp.GetUrl(), tc.wantURL)
			}
		})
	}
}

func TestResolveImageURL_RetriesConfigurationAfterCanceledContext(t *testing.T) {
	t.Parallel()

	configCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/configuration" {
			t.Errorf("unexpected path: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		configCalls++
		_ = json.NewEncoder(w).Encode(map[string]any{
			"images": map[string]any{
				"secure_base_url": "https://image.tmdb.org/t/p/",
			},
		})
	}))
	t.Cleanup(server.Close)

	client := provider.NewClient(1000)
	client.SetBaseURL(server.URL)

	ms := &metadataServer{
		provider: provider.NewProviderWithClient(client),
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := ms.ResolveImageURL(canceledCtx, &pluginv1.ResolveImageURLRequest{
		Path:    "tmdb://poster/poster.jpg",
		Variant: "featured",
	}); err == nil {
		t.Fatal("ResolveImageURL() with canceled context succeeded, want error")
	}

	resp, err := ms.ResolveImageURL(context.Background(), &pluginv1.ResolveImageURLRequest{
		Path:    "tmdb://poster/poster.jpg",
		Variant: "featured",
	})
	if err != nil {
		t.Fatalf("ResolveImageURL() after canceled context error = %v", err)
	}
	if got, want := resp.GetUrl(), "https://image.tmdb.org/t/p/w500/poster.jpg"; got != want {
		t.Fatalf("URL = %q, want %q", got, want)
	}
	if configCalls != 1 {
		t.Fatalf("configuration calls = %d, want 1", configCalls)
	}
}

func TestMetadataServerGetMetadata_IncludesReleaseDate(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/configuration":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"images": map[string]any{
					"secure_base_url": "https://image.tmdb.org/t/p/",
				},
			})
		case "/movie/123":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                123,
				"title":             "Example Movie",
				"original_title":    "Example Movie",
				"overview":          "Overview",
				"tagline":           "Tagline",
				"release_date":      "2024-01-02",
				"runtime":           120,
				"vote_average":      7.2,
				"original_language": "en",
				"genres":            []map[string]any{{"id": 1, "name": "Drama"}},
				"production_companies": []map[string]any{
					{"id": 2, "name": "Studio"},
				},
				"origin_country": []string{"US"},
				"external_ids": map[string]any{
					"imdb_id": "tt1234567",
				},
				"credits": map[string]any{
					"cast": []any{},
					"crew": []any{},
				},
				// The earliest digital (type 4) and physical (type 5) releases
				// in any country win, whatever comes earlier in another type.
				"release_dates": map[string]any{
					"results": []any{
						map[string]any{"iso_3166_1": "US", "release_dates": []any{
							map[string]any{"type": 3, "release_date": "2024-01-02T00:00:00.000Z"},
							map[string]any{"type": 4, "release_date": "2024-03-12T00:00:00.000Z"},
						}},
						map[string]any{"iso_3166_1": "GB", "release_dates": []any{
							map[string]any{"type": 1, "release_date": "2023-09-01T00:00:00.000Z"},
							map[string]any{"type": 4, "release_date": "2024-02-26T00:00:00.000Z"},
							map[string]any{"type": 5, "release_date": "2024-02-01T00:00:00.000Z"},
						}},
						map[string]any{"iso_3166_1": "DE", "release_dates": []any{
							// Sorts first but doesn't parse, so it must be skipped.
							map[string]any{"type": 4, "release_date": "2023-13-01T00:00:00.000Z"},
							map[string]any{"type": 5, "release_date": "2024-04-02T00:00:00.000Z"},
						}},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := provider.NewClient(1000)
	client.SetBaseURL(server.URL)

	ms := &metadataServer{
		provider: provider.NewProviderWithClient(client),
	}

	resp, err := ms.GetMetadata(context.Background(), &pluginv1.GetMetadataRequest{
		ProviderId: "123",
		ItemType:   "movie",
	})
	if err != nil {
		t.Fatalf("GetMetadata() error = %v", err)
	}

	if got := metadataItemReleaseDate(t, resp.GetItem()); got != "2024-01-02" {
		t.Fatalf("release_date = %q, want 2024-01-02", got)
	}
	if got := resp.GetItem().GetMetadata().GetFields()["digital_release_date"].GetStringValue(); got != "2024-02-26" {
		t.Fatalf("metadata digital_release_date = %q, want 2024-02-26", got)
	}
	if got := resp.GetItem().GetMetadata().GetFields()["physical_release_date"].GetStringValue(); got != "2024-02-01" {
		t.Fatalf("metadata physical_release_date = %q, want 2024-02-01", got)
	}
}

func TestMetadataServerGetMetadata_IncludesVideosAndLocalizedTitles(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/configuration":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"images": map[string]any{
					"secure_base_url": "https://image.tmdb.org/t/p/",
				},
			})
		case "/movie/123":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":    123,
				"title": "Example Movie", "original_title": "Exemple", "original_language": "fr",
				"translations": map[string]any{"translations": []map[string]any{
					{"iso_3166_1": "DE", "iso_639_1": "de", "data": map[string]any{"title": "Beispielfilm", "overview": "Ein Film.", "tagline": "Ein Spruch."}},
					{"iso_3166_1": "FR", "iso_639_1": "fr", "data": map[string]any{"title": ""}},
				}},
				"videos": map[string]any{
					"results": []map[string]any{
						{
							"id":           "video-1",
							"iso_639_1":    "en",
							"key":          "dQw4w9WgXcQ",
							"name":         "Official Trailer",
							"site":         "YouTube",
							"size":         1080,
							"type":         "Trailer",
							"official":     true,
							"published_at": "2024-01-15T00:00:00.000Z",
						},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := provider.NewClient(1000)
	client.SetBaseURL(server.URL)

	ms := &metadataServer{
		provider: provider.NewProviderWithClient(client),
	}

	resp, err := ms.GetMetadata(context.Background(), &pluginv1.GetMetadataRequest{
		ProviderId: "123",
		ItemType:   "movie",
	})
	if err != nil {
		t.Fatalf("GetMetadata() error = %v", err)
	}

	videos := resp.GetItem().GetVideos()
	if len(videos) != 1 {
		t.Fatalf("len(videos) = %d, want 1", len(videos))
	}

	want := &pluginv1.VideoRecord{
		ProviderKey: "video-1",
		Kind:        "trailer",
		Site:        "youtube",
		SiteKey:     "dQw4w9WgXcQ",
		Name:        "Official Trailer",
		Language:    "en",
		IsOfficial:  true,
		SizeHint:    1080,
		PublishedAt: "2024-01-15T00:00:00.000Z",
	}
	if !proto.Equal(videos[0], want) {
		t.Fatalf("videos[0] = %+v, want %+v", videos[0], want)
	}

	titles := resp.GetItem().GetLocalizedTitles()
	wantTitles := []*pluginv1.LocalizedTitle{{Title: "Beispielfilm", Language: "de-DE"}, {Title: "Exemple", Language: "fr-FR"}}
	if !slices.EqualFunc(titles, wantTitles, func(a, b *pluginv1.LocalizedTitle) bool { return proto.Equal(a, b) }) {
		t.Fatalf("localized titles = %v, want %v", titles, wantTitles)
	}
	// French has neither an overview nor a tagline.
	descriptions := resp.GetItem().GetLocalizedDescriptions()
	wantDescription := &pluginv1.LocalizedDescription{Overview: "Ein Film.", Tagline: "Ein Spruch.", Language: "de-DE"}
	if len(descriptions) != 1 || !proto.Equal(descriptions[0], wantDescription) {
		t.Fatalf("localized descriptions = %v, want only %v", descriptions, wantDescription)
	}
}

func TestMetadataRequestFromProto_CarriesContextFields(t *testing.T) {
	req := &pluginv1.GetMetadataRequest{
		ProviderId: "123",
		ItemType:   "movie",
		ProviderIds: mustStruct(t, map[string]any{
			"imdb": "tt1234567",
		}),
		Language: "fr",
		FilePath: "/media/movies/example.mkv",
	}

	got := metadataRequestFromProto(req, "tmdb")

	if got.ContentType != "movie" {
		t.Fatalf("ContentType = %q, want movie", got.ContentType)
	}
	if got.Language != "fr" {
		t.Fatalf("Language = %q, want fr", got.Language)
	}
	if got.FilePath != "/media/movies/example.mkv" {
		t.Fatalf("FilePath = %q, want /media/movies/example.mkv", got.FilePath)
	}

	wantIDs := map[string]string{
		"tmdb": "123",
		"imdb": "tt1234567",
	}
	if !reflect.DeepEqual(got.ProviderIDs, wantIDs) {
		t.Fatalf("ProviderIDs = %#v, want %#v", got.ProviderIDs, wantIDs)
	}
}

func TestAssetRequestsFromProto_CarryProviderContext(t *testing.T) {
	specials := int32(0)
	imageReq := imageRequestFromProto(&pluginv1.GetImagesRequest{
		ProviderId: "123",
		ItemType:   "series",
		ProviderIds: mustStruct(t, map[string]any{
			"imdb": "tt1234567",
		}),
		Language:     "es",
		SeasonNumber: &specials,
	}, "tmdb")
	if imageReq.ContentType != "series" {
		t.Fatalf("image ContentType = %q, want series", imageReq.ContentType)
	}
	if imageReq.Language != "es" {
		t.Fatalf("image Language = %q, want es", imageReq.Language)
	}
	if imageReq.SeasonNumber == nil || *imageReq.SeasonNumber != 0 {
		t.Fatalf("image SeasonNumber = %v, want present Specials value 0", imageReq.SeasonNumber)
	}
	if !reflect.DeepEqual(imageReq.ProviderIDs, map[string]string{
		"tmdb": "123",
		"imdb": "tt1234567",
	}) {
		t.Fatalf("image ProviderIDs = %#v", imageReq.ProviderIDs)
	}
	if got := imageRequestFromProto(&pluginv1.GetImagesRequest{}, "tmdb"); got.SeasonNumber != nil {
		t.Fatalf("absent season number mapped as %v", got.SeasonNumber)
	}

	seasonsReq := seasonsRequestFromProto(&pluginv1.GetSeasonsRequest{
		SeriesProviderId: "series-1",
		ProviderIds: mustStruct(t, map[string]any{
			"tvdb": "81189",
		}),
	}, "tmdb")
	if seasonsReq.ContentType != "series" {
		t.Fatalf("seasons ContentType = %q, want series", seasonsReq.ContentType)
	}
	if !reflect.DeepEqual(seasonsReq.ProviderIDs, map[string]string{
		"tmdb": "series-1",
		"tvdb": "81189",
	}) {
		t.Fatalf("seasons ProviderIDs = %#v", seasonsReq.ProviderIDs)
	}

	episodesReq := episodesRequestFromProto(&pluginv1.GetEpisodesRequest{
		SeriesProviderId: "series-1",
		SeasonNumber:     2,
		ProviderIds: mustStruct(t, map[string]any{
			"tvdb": "81189",
		}),
	}, "tmdb")
	if episodesReq.SeasonNumber != 2 {
		t.Fatalf("SeasonNumber = %d, want 2", episodesReq.SeasonNumber)
	}
	if !reflect.DeepEqual(episodesReq.ProviderIDs, map[string]string{
		"tmdb": "series-1",
		"tvdb": "81189",
	}) {
		t.Fatalf("episodes ProviderIDs = %#v", episodesReq.ProviderIDs)
	}
}

func TestMetadataServerGetPersonDetail_CanonicalizesProfilePath(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/person/287":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             287,
				"name":           "Brad Pitt",
				"biography":      "Biography",
				"birthday":       "1963-12-18",
				"place_of_birth": "Shawnee, Oklahoma, USA",
				"profile_path":   "/brad.jpg",
				"external_ids": map[string]any{
					"imdb_id": "nm0000093",
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := provider.NewClient(1000)
	client.SetBaseURL(server.URL)

	ms := &metadataServer{
		provider: provider.NewProviderWithClient(client),
	}

	resp, err := ms.GetPersonDetail(context.Background(), &pluginv1.GetPersonDetailRequest{
		ProviderIds: mustStruct(t, map[string]any{
			"tmdb": "287",
		}),
	})
	if err != nil {
		t.Fatalf("GetPersonDetail() error = %v", err)
	}
	if resp.GetPerson() == nil {
		t.Fatal("expected person detail record")
	}
	if resp.GetPerson().GetPhotoPath() != "tmdb://profile/brad.jpg" {
		t.Fatalf("PhotoPath = %q, want tmdb://profile/brad.jpg", resp.GetPerson().GetPhotoPath())
	}
	if resp.GetPerson().GetProviderIds().AsMap()["imdb"] != "nm0000093" {
		t.Fatalf("provider_ids[imdb] = %v, want nm0000093", resp.GetPerson().GetProviderIds().AsMap()["imdb"])
	}
}

func TestItemRatingsStructAddsTMDBSource(t *testing.T) {
	tests := []struct {
		name    string
		ratings metadata.Ratings
		want    map[string]any
	}{
		{
			name:    "score and votes",
			ratings: metadata.Ratings{TMDB: 7.634, TMDBVotes: 18523},
			want: map[string]any{
				"tmdb":    7.634,
				"sources": map[string]any{"tmdb": map[string]any{"score": 76.34, "votes": float64(18523)}},
			},
		},
		{
			name:    "no votes leaves votes out",
			ratings: metadata.Ratings{TMDB: 10},
			want: map[string]any{
				"tmdb":    10.0,
				"sources": map[string]any{"tmdb": map[string]any{"score": 100.0}},
			},
		},
		{
			name:    "score rounds away float noise",
			ratings: metadata.Ratings{TMDB: 9.123, TMDBVotes: 2},
			want: map[string]any{
				"tmdb":    9.123,
				"sources": map[string]any{"tmdb": map[string]any{"score": 91.23, "votes": float64(2)}},
			},
		},
		{
			name:    "no TMDB average sends no source",
			ratings: metadata.Ratings{IMDB: 8.1, TMDBVotes: 5},
			want:    map[string]any{"imdb": 8.1},
		},
		{
			name:    "no ratings",
			ratings: metadata.Ratings{},
			want:    nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := itemRatingsStruct(tt.ratings)
			if tt.want == nil {
				if got != nil {
					t.Fatalf("itemRatingsStruct() = %v, want nil", got.AsMap())
				}
				return
			}
			if !reflect.DeepEqual(got.AsMap(), tt.want) {
				t.Fatalf("itemRatingsStruct() = %v, want %v", got.AsMap(), tt.want)
			}
		})
	}
}

func TestMetadataServer_SendsTMDBVotesForMoviesAndSeriesOnly(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/configuration":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"images": map[string]any{
					"secure_base_url": "https://image.tmdb.org/t/p/",
				},
			})
		case "/movie/550":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":           550,
				"title":        "Movie",
				"vote_average": 8.438,
				"vote_count":   31250,
			})
		case "/tv/1399":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":           1399,
				"name":         "Series",
				"vote_average": 8.5,
				"vote_count":   25611,
			})
		case "/tv/1399/season/1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": 70, "season_number": 1,
				"episodes": []map[string]any{{
					"id":             63056,
					"season_number":  1,
					"episode_number": 1,
					"vote_average":   7.9,
					"vote_count":     420,
				}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := provider.NewClient(1000)
	client.SetBaseURL(server.URL)

	ms := &metadataServer{
		provider: provider.NewProviderWithClient(client),
	}

	tests := []struct {
		itemType   string
		providerID string
		want       map[string]any
	}{
		{
			itemType:   "movie",
			providerID: "550",
			want: map[string]any{
				"tmdb":    8.438,
				"sources": map[string]any{"tmdb": map[string]any{"score": 84.38, "votes": float64(31250)}},
			},
		},
		{
			itemType:   "series",
			providerID: "1399",
			want: map[string]any{
				"tmdb":    8.5,
				"sources": map[string]any{"tmdb": map[string]any{"score": 85.0, "votes": float64(25611)}},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.itemType, func(t *testing.T) {
			resp, err := ms.GetMetadata(context.Background(), &pluginv1.GetMetadataRequest{
				ProviderId: tt.providerID,
				ItemType:   tt.itemType,
			})
			if err != nil {
				t.Fatalf("GetMetadata() error = %v", err)
			}
			if got := resp.GetItem().GetRatings().AsMap(); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("ratings = %v, want %v", got, tt.want)
			}
		})
	}

	t.Run("episodes keep only the average", func(t *testing.T) {
		resp, err := ms.GetEpisodes(context.Background(), &pluginv1.GetEpisodesRequest{
			SeriesProviderId: "1399",
			SeasonNumber:     1,
		})
		if err != nil {
			t.Fatalf("GetEpisodes() error = %v", err)
		}
		if len(resp.GetEpisodes()) != 1 {
			t.Fatalf("len(episodes) = %d, want 1", len(resp.GetEpisodes()))
		}
		want := map[string]any{"tmdb": 7.9}
		if got := resp.GetEpisodes()[0].GetRatings().AsMap(); !reflect.DeepEqual(got, want) {
			t.Fatalf("episode ratings = %v, want %v", got, want)
		}
	})
}

func TestMetadataServerEpisodeOrders(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/configuration":
			_, _ = w.Write([]byte(`{"images": {"secure_base_url": "https://image.example/"}}`))
		case "/tv/1399":
			_, _ = w.Write([]byte(`{"id": 1399, "name": "Example Show", "seasons": [{"season_number": 1, "episode_count": 2}]}`))
		case "/tv/1399/episode_groups":
			_, _ = w.Write([]byte(`{"id": 1399, "results": [{"id": "abs1", "name": "Absolute Order", "type": 2, "group_count": 1, "episode_count": 2}]}`))
		case "/tv/episode_group/abs1":
			_, _ = w.Write([]byte(`{"id": "abs1", "type": 2, "groups": [{"id": "g1", "name": "Disc 1", "order": 0, "episodes": [
				{"id": 1002, "name": "Two", "season_number": 1, "episode_number": 2, "order": 0},
				{"id": 1001, "name": "One", "season_number": 1, "episode_number": 1, "order": 1}]}]}`))
		case "/tv/episode_group/gone":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"status_code": 34, "status_message": "The resource you requested could not be found."}`))
		default:
			t.Errorf("unexpected TMDB request: %s", r.URL.String())
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	t.Cleanup(server.Close)
	client := provider.NewClient(1000)
	client.SetBaseURL(server.URL)
	ms := &metadataServer{provider: provider.NewProviderWithClient(client)}
	ctx := context.Background()

	list, err := ms.ListEpisodeOrders(ctx, &pluginv1.ListEpisodeOrdersRequest{SeriesProviderId: "1399"})
	if err != nil {
		t.Fatalf("ListEpisodeOrders() error = %v", err)
	}
	wantOrders := []*pluginv1.EpisodeOrder{
		{Id: "default", Name: "Aired order", Kind: "aired", SeasonCount: 1, EpisodeCount: 2, IsDefault: true},
		{Id: "abs1", Name: "Absolute Order", Kind: "absolute", SeasonCount: 1, EpisodeCount: 2},
	}
	if !proto.Equal(&pluginv1.ListEpisodeOrdersResponse{Orders: wantOrders}, list) {
		t.Fatalf("ListEpisodeOrders() = %v", list)
	}

	seasons, err := ms.GetSeasons(ctx, &pluginv1.GetSeasonsRequest{SeriesProviderId: "1399", Ordering: "abs1"})
	if err != nil {
		t.Fatalf("GetSeasons() error = %v", err)
	}
	if len(seasons.GetSeasons()) != 1 || seasons.GetSeasons()[0].GetTitle() != "Disc 1" {
		t.Fatalf("GetSeasons() = %v, want the Disc 1 group", seasons)
	}

	episodes, err := ms.GetEpisodes(ctx, &pluginv1.GetEpisodesRequest{SeriesProviderId: "1399", SeasonNumber: 1, Ordering: "abs1"})
	if err != nil {
		t.Fatalf("GetEpisodes() error = %v", err)
	}
	first := episodes.GetEpisodes()[0]
	if first.GetProviderIds().GetFields()["tmdb"].GetStringValue() != "1002" || first.GetEpisodeNumber() != 1 ||
		first.DefaultSeasonNumber == nil || first.GetDefaultSeasonNumber() != 1 || first.GetDefaultEpisodeNumber() != 2 ||
		first.AbsoluteNumber == nil || first.GetAbsoluteNumber() != 1 {
		t.Fatalf("GetEpisodes()[0] = %v, want TMDB 1002 as E1 with default S1E2 and absolute 1", first)
	}

	if _, err := ms.GetSeasons(ctx, &pluginv1.GetSeasonsRequest{SeriesProviderId: "1399", Ordering: "gone"}); status.Code(err) != codes.NotFound {
		t.Fatalf("GetSeasons(unknown ordering) error = %v, want NOT_FOUND", err)
	}
	if _, err := ms.GetEpisodes(ctx, &pluginv1.GetEpisodesRequest{SeriesProviderId: "1399", SeasonNumber: 1, Ordering: "gone"}); status.Code(err) != codes.NotFound {
		t.Fatalf("GetEpisodes(unknown ordering) error = %v, want NOT_FOUND", err)
	}
}
