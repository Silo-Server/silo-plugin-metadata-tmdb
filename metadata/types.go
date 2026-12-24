package metadata

import (
	"strings"

	"github.com/Silo-Server/silo-plugin-tmdb/models"
)

// SearchQuery is passed to SearchProvider.Search().
type SearchQuery struct {
	Title       string
	Year        int
	ContentType string            // "movie" or "series"
	ProviderIDs map[string]string // Accumulated IDs from prior providers
	Language    string            // ISO 639-1 code from library preference
}

// SearchResult is returned from SearchProvider.Search().
type SearchResult struct {
	Name             string
	OriginalTitle    string
	TitleAliases     []TitleAlias
	TitleLanguage    string
	TitleIsFallback  bool
	OriginalLanguage string
	Year             int
	ProviderIDs      map[string]string
	ImageURL         string
	Overview         string
	Provider         string // Slug of the provider that returned this
}

// TitleAlias is a provider-confirmed title for the same work.
type TitleAlias struct {
	Title    string
	Language string
	Kind     string
}

// LocalizedTitle is the work's title in one language, a BCP 47 tag.
type LocalizedTitle struct {
	Title    string
	Language string
}

// LocalizedDescription is the work's overview and tagline in one language, a
// BCP 47 tag. Either can be empty.
type LocalizedDescription struct {
	Overview string
	Tagline  string
	Language string
}

// MetadataRequest is passed to MetadataProvider.GetMetadata().
type MetadataRequest struct {
	ProviderIDs map[string]string
	ContentType string
	Language    string
	FilePath    string
}

// PersonDetailRequest is passed to person detail lookups.
type PersonDetailRequest struct {
	ProviderIDs map[string]string
	Language    string
}

// PersonDetailResult carries person-level metadata from a provider.
type PersonDetailResult struct {
	Name           string
	SortName       string
	Bio            string
	BirthDate      string
	DeathDate      string
	Birthplace     string
	Homepage       string
	PhotoPath      string
	PhotoThumbhash string
	ProviderIDs    map[string]string
}

// MetadataResult carries structured metadata from a single provider.
type MetadataResult struct {
	HasMetadata           bool
	ProviderIDs           map[string]string
	Title                 string
	OriginalTitle         string
	SortTitle             string
	Overview              string
	Tagline               string
	Year                  int
	Runtime               int
	Genres                []string
	Keywords              []string
	Studios               []string
	Networks              []string
	Countries             []string
	OriginalLanguage      string
	TitleAliases          []TitleAlias
	TitleAliasesComplete  bool
	LocalizedTitles       []LocalizedTitle
	LocalizedDescriptions []LocalizedDescription
	TitleLanguage         string
	TitleIsFallback       bool
	ContentRating         string
	Ratings               Ratings
	People                []models.ItemPerson
	PosterPath            string
	PosterThumbhash       string
	BackdropPath          string
	BackdropThumbhash     string
	LogoPath              string
	ReleaseDate           string
	SeasonCount           int
	FirstAirDate          string
	LastAirDate           string
	// ShowStatus is the TMDB series lifecycle status verbatim ("Returning
	// Series", "Ended", "Canceled", ...); the host normalizes spellings.
	ShowStatus string
	Videos     []VideoResult
	// DigitalReleaseDate and PhysicalReleaseDate are a movie's earliest
	// digital (TMDB release type 4) and physical (type 5) releases in any
	// country, YYYY-MM-DD.
	DigitalReleaseDate  string
	PhysicalReleaseDate string
}

// VideoResult carries a remote promotional/supplemental video (trailer,
// teaser, featurette, ...) hosted on an external site such as YouTube.
type VideoResult struct {
	ProviderKey string // Provider-scoped video ID (e.g. TMDB video id)
	Kind        string // Normalized kind: "trailer", "teaser", "featurette", ...
	Site        string // Lowercase hosting site, e.g. "youtube", "vimeo"
	SiteKey     string // Site-specific video key
	Name        string
	Language    string // ISO 639-1 code
	IsOfficial  bool
	SizeHint    int // e.g. 1080
	PublishedAt string
}

// Ratings holds ratings from multiple sources.
type Ratings struct {
	IMDB       float64
	TMDB       float64
	TMDBVotes  int // votes behind TMDB's average; 0 when TMDB reports none
	RTCritic   float64
	RTAudience float64
}

// ImageRequest is passed to ImageProvider.GetImages().
type ImageRequest struct {
	ProviderIDs map[string]string
	ContentType string
	Language    string
	// SeasonNumber is present only for a season artwork gallery. A pointer is
	// required because season zero is Specials rather than an unset value.
	SeasonNumber *int
}

// RemoteImage describes an available image from a provider.
type RemoteImage struct {
	URL          string
	Type         ImageType
	Language     string
	Width        int
	Height       int
	Rating       float64
	SeasonNumber *int
	IncludesText *bool // nil when the provider does not report text presence
}

// ImageType classifies image purpose.
type ImageType int

const (
	ImagePoster ImageType = iota
	ImageBackdrop
	ImageLogo
	ImageStill
)

// SeasonsRequest is passed to EpisodeProvider.GetSeasons().
type SeasonsRequest struct {
	ProviderIDs map[string]string
	ContentType string
	Language    string
	// Ordering is an EpisodeOrder.ID; empty means the default order.
	Ordering string
}

// EpisodesRequest is passed to EpisodeProvider.GetEpisodes().
type EpisodesRequest struct {
	ProviderIDs  map[string]string
	SeasonNumber int
	Language     string
	// Ordering is an EpisodeOrder.ID; empty means the default order.
	// SeasonNumber is then a season of that order.
	Ordering string
}

// EpisodeOrdersRequest is passed to EpisodeProvider.ListEpisodeOrders().
type EpisodeOrdersRequest struct {
	ProviderIDs map[string]string
	Language    string
}

// EpisodeOrder is one way a provider arranges a series' episodes into seasons.
// Kind uses the SDK's open vocabulary (aired, dvd, absolute, digital,
// story_arc, production, tv, alternate).
type EpisodeOrder struct {
	ID           string
	Name         string
	Kind         string
	Description  string
	SeasonCount  int
	EpisodeCount int
	IsDefault    bool
}

// SeasonResult carries season data from a provider.
type SeasonResult struct {
	ContentID    string
	SeasonNumber int
	Title        string
	Overview     string
	AirDate      string
	PosterPath   string
	Episodes     []EpisodeResult
}

// EpisodeResult carries episode data from a provider.
type EpisodeResult struct {
	ContentID     string
	ProviderIDs   map[string]string
	SeasonNumber  int
	EpisodeNumber int
	Title         string
	Overview      string
	AirDate       string
	Runtime       int
	Ratings       Ratings
	StillPath     string
	// AbsoluteNumber is the episode's position through the whole series,
	// specials excluded, when the order defines one.
	AbsoluteNumber *int
	// DefaultSeasonNumber and DefaultEpisodeNumber are the episode's
	// coordinates in the default order, set when another order was served.
	DefaultSeasonNumber  *int
	DefaultEpisodeNumber *int
}

// NormalizeOriginalLanguage lowercases and trims whitespace from a language code.
func NormalizeOriginalLanguage(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}
