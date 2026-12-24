package provider

import "slices"

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	cp := *p
	return &cp
}

func cloneCredits(c *Credits) *Credits {
	if c == nil {
		return nil
	}
	return &Credits{
		Cast: slices.Clone(c.Cast),
		Crew: slices.Clone(c.Crew),
	}
}

func cloneImageSet(s *ImageSet) *ImageSet {
	if s == nil {
		return nil
	}
	return &ImageSet{
		Backdrops: slices.Clone(s.Backdrops),
		Logos:     slices.Clone(s.Logos),
		Posters:   slices.Clone(s.Posters),
		Stills:    slices.Clone(s.Stills),
	}
}

func cloneVideos(v *VideosWrapper) *VideosWrapper {
	if v == nil {
		return nil
	}
	return &VideosWrapper{
		Results: slices.Clone(v.Results),
	}
}

func cloneMovieKeywords(k *MovieKeywords) *MovieKeywords {
	if k == nil {
		return nil
	}
	return &MovieKeywords{
		Keywords: slices.Clone(k.Keywords),
	}
}

func cloneTVKeywords(k *TVKeywords) *TVKeywords {
	if k == nil {
		return nil
	}
	return &TVKeywords{
		Results: slices.Clone(k.Results),
	}
}

func cloneReleaseDates(rd *ReleaseDatesWrapper) *ReleaseDatesWrapper {
	if rd == nil {
		return nil
	}
	var results []ReleaseDateCountry
	if rd.Results != nil {
		results = make([]ReleaseDateCountry, len(rd.Results))
		for i, c := range rd.Results {
			results[i] = ReleaseDateCountry{
				ISO3166_1:    c.ISO3166_1,
				ReleaseDates: slices.Clone(c.ReleaseDates),
			}
		}
	}
	return &ReleaseDatesWrapper{Results: results}
}

func cloneContentRatings(cr *ContentRatingsWrapper) *ContentRatingsWrapper {
	if cr == nil {
		return nil
	}
	return &ContentRatingsWrapper{
		Results: slices.Clone(cr.Results),
	}
}

func cloneMovieAlternativeTitles(at *MovieAlternativeTitles) *MovieAlternativeTitles {
	if at == nil {
		return nil
	}
	return &MovieAlternativeTitles{
		Titles: slices.Clone(at.Titles),
	}
}

func cloneTVAlternativeTitles(at *TVAlternativeTitles) *TVAlternativeTitles {
	if at == nil {
		return nil
	}
	return &TVAlternativeTitles{
		Results: slices.Clone(at.Results),
	}
}

func cloneTitleTranslations(tt *TitleTranslations) *TitleTranslations {
	if tt == nil {
		return nil
	}
	return &TitleTranslations{
		Translations: slices.Clone(tt.Translations),
	}
}

func (m *MovieDetail) clone() *MovieDetail {
	if m == nil {
		return nil
	}
	cp := *m
	cp.Genres = slices.Clone(m.Genres)
	cp.ProductionCompanies = slices.Clone(m.ProductionCompanies)
	cp.ProductionCountries = slices.Clone(m.ProductionCountries)
	cp.SpokenLanguages = slices.Clone(m.SpokenLanguages)
	cp.OriginCountry = slices.Clone(m.OriginCountry)
	cp.BelongsToCollection = clonePtr(m.BelongsToCollection)
	cp.Credits = cloneCredits(m.Credits)
	cp.ExternalIDs = clonePtr(m.ExternalIDs)
	cp.Images = cloneImageSet(m.Images)
	cp.Keywords = cloneMovieKeywords(m.Keywords)
	cp.ReleaseDates = cloneReleaseDates(m.ReleaseDates)
	cp.AlternativeTitles = cloneMovieAlternativeTitles(m.AlternativeTitles)
	cp.Translations = cloneTitleTranslations(m.Translations)
	cp.Videos = cloneVideos(m.Videos)
	return &cp
}

func (t *TVDetail) clone() *TVDetail {
	if t == nil {
		return nil
	}
	cp := *t
	cp.Genres = slices.Clone(t.Genres)
	cp.Networks = slices.Clone(t.Networks)
	cp.ProductionCompanies = slices.Clone(t.ProductionCompanies)
	cp.OriginCountry = slices.Clone(t.OriginCountry)
	cp.SpokenLanguages = slices.Clone(t.SpokenLanguages)
	cp.Languages = slices.Clone(t.Languages)
	cp.Seasons = slices.Clone(t.Seasons)
	cp.CreatedBy = slices.Clone(t.CreatedBy)
	cp.Credits = cloneCredits(t.Credits)
	cp.ExternalIDs = clonePtr(t.ExternalIDs)
	cp.Images = cloneImageSet(t.Images)
	cp.Keywords = cloneTVKeywords(t.Keywords)
	cp.ContentRatings = cloneContentRatings(t.ContentRatings)
	cp.AlternativeTitles = cloneTVAlternativeTitles(t.AlternativeTitles)
	cp.Translations = cloneTitleTranslations(t.Translations)
	cp.Videos = cloneVideos(t.Videos)
	return &cp
}

func (s *SeasonDetail) clone() *SeasonDetail {
	if s == nil {
		return nil
	}
	cp := *s
	if s.Episodes != nil {
		cp.Episodes = make([]EpisodeDetail, len(s.Episodes))
		for i, ep := range s.Episodes {
			ep.Crew = slices.Clone(ep.Crew)
			ep.GuestStars = slices.Clone(ep.GuestStars)
			cp.Episodes[i] = ep
		}
	}
	cp.ExternalIDs = clonePtr(s.ExternalIDs)
	return &cp
}
