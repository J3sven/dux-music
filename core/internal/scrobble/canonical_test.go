package scrobble

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/duxlabs-dev/dux-music/core/internal/source"
	"github.com/duxlabs-dev/dux-music/core/internal/testenv"
)

type fakeCatalog struct {
	mu           sync.Mutex
	search       func(track, artist string) (tracks []catalogTrack, total int64, errCode int, httpStatus int)
	info         func(artist, track string) (info lfmTrackInfo, found bool, errCode int, httpStatus int)
	deezer       func(query string) (tracks []catalogTrack, total int64, errCode int, httpStatus int)
	searchCalls  int
	infoCalls    int
	deezerCalls  int
	scrobbleDown bool
	fmScrobbles  []scrobbleSubmission
	lbScrobbles  []scrobbleSubmission
}

type scrobbleSubmission struct {
	Method    string
	Artist    string
	Track     string
	Album     string
	Timestamp string
}

func (fc *fakeCatalog) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/1/validate-token", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"valid": true, "user_name": "ann"})
	})
	mux.HandleFunc("/1/submit-listens", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ListenType string `json:"listen_type"`
			Payload    []struct {
				ListenedAt int64 `json:"listened_at"`
				Meta       struct {
					Artist  string `json:"artist_name"`
					Track   string `json:"track_name"`
					Release string `json:"release_name"`
				} `json:"track_metadata"`
			} `json:"payload"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		fc.mu.Lock()
		defer fc.mu.Unlock()
		if fc.scrobbleDown {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		p := body.Payload[0]
		fc.lbScrobbles = append(fc.lbScrobbles, scrobbleSubmission{
			Method:    body.ListenType,
			Artist:    p.Meta.Artist,
			Track:     p.Meta.Track,
			Album:     p.Meta.Release,
			Timestamp: strconv.FormatInt(p.ListenedAt, 10),
		})
	})
	mux.HandleFunc("/search/track", func(w http.ResponseWriter, r *http.Request) {
		fc.mu.Lock()
		fc.deezerCalls++
		fn := fc.deezer
		fc.mu.Unlock()
		if fn == nil {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{}, "total": 0})
			return
		}
		items, total, errCode, status := fn(r.URL.Query().Get("q"))
		if status != 0 {
			w.WriteHeader(status)
		}
		if errCode != 0 {
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": errCode, "message": "error"}})
			return
		}
		if status >= 400 {
			return
		}
		data := make([]map[string]any, 0, len(items))
		for _, it := range items {
			data = append(data, map[string]any{
				"title":    it.Name,
				"duration": int(it.Duration),
				"rank":     it.Popularity,
				"artist":   map[string]any{"name": it.Artist},
				"album":    map[string]any{"title": it.Album},
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data, "total": total})
	})
	mux.HandleFunc("/2.0/", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		p := r.Form
		switch p.Get("method") {
		case "auth.getToken":
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "tok"})
		case "auth.getSession":
			_ = json.NewEncoder(w).Encode(map[string]any{"session": map[string]any{"name": "bob", "key": "sess"}})
		case "track.search":
			fc.mu.Lock()
			fc.searchCalls++
			fn := fc.search
			fc.mu.Unlock()
			if fn == nil {
				_ = json.NewEncoder(w).Encode(map[string]any{"results": map[string]any{"opensearch:totalResults": "0", "trackmatches": ""}})
				return
			}
			items, total, errCode, status := fn(p.Get("track"), p.Get("artist"))
			if status != 0 {
				w.WriteHeader(status)
			}
			if errCode != 0 {
				_ = json.NewEncoder(w).Encode(map[string]any{"error": errCode, "message": "error"})
				return
			}
			if status >= 400 {
				return
			}
			rawItems := make([]map[string]any, 0, len(items))
			for _, it := range items {
				rawItems = append(rawItems, map[string]any{
					"name":      it.Name,
					"artist":    it.Artist,
					"listeners": strconv.FormatInt(it.Popularity, 10),
				})
			}
			var trackField any = rawItems
			if len(rawItems) == 1 {
				// Exercise Last.fm's single-object quirk.
				trackField = rawItems[0]
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": map[string]any{
					"opensearch:totalResults": strconv.FormatInt(total, 10),
					"trackmatches":            map[string]any{"track": trackField},
				},
			})
		case "track.getInfo":
			fc.mu.Lock()
			fc.infoCalls++
			fn := fc.info
			fc.mu.Unlock()
			if fn == nil {
				_ = json.NewEncoder(w).Encode(map[string]any{"error": 6, "message": "Track not found"})
				return
			}
			info, found, errCode, status := fn(p.Get("artist"), p.Get("track"))
			if status != 0 {
				w.WriteHeader(status)
			}
			if errCode != 0 {
				_ = json.NewEncoder(w).Encode(map[string]any{"error": errCode, "message": "error"})
				return
			}
			if status >= 400 {
				return
			}
			if !found {
				_ = json.NewEncoder(w).Encode(map[string]any{"error": 6, "message": "Track not found"})
				return
			}
			trackObj := map[string]any{
				"name":      info.Name,
				"duration":  strconv.FormatInt(int64(info.Duration*1000), 10),
				"listeners": strconv.FormatInt(info.Listeners, 10),
				"playcount": strconv.FormatInt(info.Playcount, 10),
				"artist":    map[string]any{"name": info.Artist},
			}
			if info.Album != "" {
				trackObj["album"] = map[string]any{"title": info.Album}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"track": trackObj})
		case "track.scrobble", "track.updateNowPlaying":
			fc.mu.Lock()
			defer fc.mu.Unlock()
			if fc.scrobbleDown {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			fc.fmScrobbles = append(fc.fmScrobbles, scrobbleSubmission{
				Method:    p.Get("method"),
				Artist:    p.Get("artist"),
				Track:     p.Get("track"),
				Album:     p.Get("album"),
				Timestamp: p.Get("timestamp"),
			})
			_ = json.NewEncoder(w).Encode(map[string]any{})
		}
	})
	return mux
}

func (fc *fakeCatalog) take() (fm, lb []scrobbleSubmission) {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	fm, lb = fc.fmScrobbles, fc.lbScrobbles
	fc.fmScrobbles, fc.lbScrobbles = nil, nil
	return fm, lb
}

func newCanonicalService(t *testing.T, l Libraries, fc *fakeCatalog, dir string) *Service {
	t.Helper()
	ctx := context.Background()
	cfg := Config{
		ConfigDir: dir, StateDir: dir, Libraries: l, Secrets: secrets(t, dir),
		Publish:         func(string, any) {},
		HTTP:            &http.Client{Transport: inProcess{fc.handler()}},
		ListenBrainzURL: "http://lb.example",
		LastFMURL:       "http://fm.example/2.0/",
		LastFMAuthURL:   "https://auth.example/",
		DeezerURL:       "http://dz.example/search/track",
	}
	s := New(ctx, cfg)
	_, err := s.StartLastFM(ctx, "pro-key", "pro-secret")
	require.NoError(t, err)
	require.NoError(t, s.FinishLastFM(ctx))
	require.NoError(t, s.ConnectListenBrainz(ctx, "good"))
	return s
}

func TestCanonicalMatchingUsesMostScrobbledVersion(t *testing.T) {
	s := testenv.NewSteps(t)
	fc := &fakeCatalog{}
	srv := &serverSource{localSource: localSource{"ytm"}}
	l := libs{"ytm": srv, "local": localSource{"local"}}
	svc := newCanonicalService(t, l, fc, t.TempDir())
	require.NoError(s, svc.SetLibraryMatch("ytm", true))

	s.Step("noisy upload title splits embedded artist, ignores dirty Last.fm entry, and caches across now playing and played")
	fc.search = func(track, artist string) ([]catalogTrack, int64, int, int) {
		if strings.EqualFold(artist, "Bakar") {
			return []catalogTrack{
				{Name: "Hell N Back (Official Video)", Artist: "Bakar", Popularity: 999999},
				{Name: "Hell N Back", Artist: "Bakar", Popularity: 500000},
			}, 2, 0, 0
		}
		return nil, 0, 0, 0
	}
	fc.info = func(artist, track string) (lfmTrackInfo, bool, int, int) {
		if artist == "Bakar" && track == "Hell N Back" {
			return lfmTrackInfo{
				Name: "Hell N Back", Artist: "Bakar", Album: "Will You Be My Yellow?",
				Duration: 213, Listeners: 500000, Playcount: 4200000,
			}, true, 0, 0
		}
		return lfmTrackInfo{}, false, 0, 0
	}
	noisy := source.Track{
		Library: "ytm", ID: "vid1", Artist: "Random Uploads",
		Title: "Bakar - Hell N Back (Official Video) | YouTube", Duration: 213,
	}
	svc.report(noisy, true, time.Time{})
	svc.report(noisy, false, time.Unix(1700000000, 0))
	fm, lb := fc.take()
	require.Len(s, fm, 2)
	require.Len(s, lb, 2)
	assert.Equal(s, scrobbleSubmission{Method: "track.updateNowPlaying", Artist: "Bakar", Track: "Hell N Back", Album: "Will You Be My Yellow?"}, fm[0])
	assert.Equal(s, scrobbleSubmission{Method: "track.scrobble", Artist: "Bakar", Track: "Hell N Back", Album: "Will You Be My Yellow?", Timestamp: "1700000000"}, fm[1])
	assert.Equal(s, scrobbleSubmission{Method: "single", Artist: "Bakar", Track: "Hell N Back", Album: "Will You Be My Yellow?", Timestamp: "1700000000"}, lb[1])
	assert.Equal(s, 1, fc.searchCalls, "cached across now playing and played")
	assert.Equal(s, 1, fc.infoCalls)

	s.Step("featured multi-artist recording picks the highest playcount canonical spelling")
	fullTitle := "Flower In A Hurricane (feat. Tame Impala, SZA, King Gizzard & the Lizard Wizard) [From GTAVI: Original Score]"
	fc.search = func(track, artist string) ([]catalogTrack, int64, int, int) {
		return []catalogTrack{
			{Name: "Flower In A Hurricane [From GTAVI: Original Score]", Artist: "Justice", Popularity: 12000},
			{Name: fullTitle, Artist: "Justice", Popularity: 45000},
			{Name: "Flower In A Hurricane (feat. Somebody Else)", Artist: "Justice", Popularity: 80000},
		}, 3, 0, 0
	}
	fc.info = func(artist, track string) (lfmTrackInfo, bool, int, int) {
		switch track {
		case fullTitle:
			return lfmTrackInfo{Name: fullTitle, Artist: "Justice", Album: "Pusher", Duration: 225, Listeners: 45000, Playcount: 320000}, true, 0, 0
		default:
			return lfmTrackInfo{Name: track, Artist: artist, Album: "Single", Duration: 225, Listeners: 12000, Playcount: 50000}, true, 0, 0
		}
	}
	flower := source.Track{
		Library: "ytm", ID: "vid2", Artist: "Justice",
		Artists: []source.ArtistRef{
			{Name: "Justice"}, {Name: "Tame Impala"}, {Name: "SZA"}, {Name: "Grand Theft Auto VI"},
		},
		Title: "Flower In A Hurricane [From GTAVI: Original Score]", Duration: 225,
	}
	svc.report(flower, false, time.Unix(1700000100, 0))
	fm, lb = fc.take()
	require.Len(s, fm, 1)
	assert.Equal(s, "Justice", fm[0].Artist)
	assert.Equal(s, fullTitle, fm[0].Track)
	assert.Equal(s, "Pusher", fm[0].Album)
	require.Len(s, lb, 1)
	assert.Equal(s, "Justice", lb[0].Artist)
	assert.Equal(s, fullTitle, lb[0].Track)

	s.Step("remaster tags unify with the higher-scrobbled studio track")
	fc.search = func(track, artist string) ([]catalogTrack, int64, int, int) {
		return []catalogTrack{
			{Name: "Bohemian Rhapsody - Remastered 2011", Artist: "Queen", Popularity: 400000},
			{Name: "Bohemian Rhapsody", Artist: "Queen", Popularity: 1500000},
		}, 2, 0, 0
	}
	fc.info = func(artist, track string) (lfmTrackInfo, bool, int, int) {
		if track == "Bohemian Rhapsody" {
			return lfmTrackInfo{Name: "Bohemian Rhapsody", Artist: "Queen", Album: "A Night at the Opera", Duration: 354, Listeners: 1500000, Playcount: 25000000}, true, 0, 0
		}
		return lfmTrackInfo{Name: track, Artist: artist, Duration: 354, Listeners: 400000, Playcount: 2000000}, true, 0, 0
	}
	svc.report(source.Track{Library: "ytm", ID: "vid3", Artist: "Queen - Topic", Title: "Bohemian Rhapsody (Remastered 2011)", Duration: 354}, false, time.Unix(1700000200, 0))
	fm, _ = fc.take()
	require.Len(s, fm, 1)
	assert.Equal(s, "Bohemian Rhapsody", fm[0].Track)
	assert.Equal(s, "A Night at the Opera", fm[0].Album)

	s.Step("libraries without matching enabled scrobble raw without hitting search")
	beforeSearch := fc.searchCalls
	svc.report(source.Track{Library: "local", ID: "loc1", Artist: "Local Artist", Title: "Raw Title (Demo)"}, false, time.Unix(1700000300, 0))
	fm, _ = fc.take()
	require.Len(s, fm, 1)
	assert.Equal(s, "Raw Title (Demo)", fm[0].Track)
	assert.Equal(s, beforeSearch, fc.searchCalls)
}

func TestCanonicalStrictModeSkipsUnmatchedAndAmbiguous(t *testing.T) {
	cases := []struct {
		name   string
		track  source.Track
		search []catalogTrack
		total  int64
		infos  map[string]lfmTrackInfo
		want   string // empty means skipped
	}{
		{
			name:   "no results",
			track:  source.Track{Library: "ytm", ID: "1", Artist: "Nobody", Title: "Unknown Song", Duration: 200},
			search: nil,
		},
		{
			name:   "live version does not match studio",
			track:  source.Track{Library: "ytm", ID: "2", Artist: "Bakar", Title: "Hell N Back (Live)", Duration: 213},
			search: []catalogTrack{{Name: "Hell N Back", Artist: "Bakar", Popularity: 500000}},
			total:  1,
			infos:  map[string]lfmTrackInfo{"Hell N Back": {Name: "Hell N Back", Artist: "Bakar", Duration: 213, Playcount: 500000}},
		},
		{
			name:   "multipart live year mismatch",
			track:  source.Track{Library: "ytm", ID: "3", Artist: "Bakar", Title: "A Very Long Song Title - Live - 2024", Duration: 213},
			search: []catalogTrack{{Name: "A Very Long Song Title - Live - 2023", Artist: "Bakar", Popularity: 10000}},
			total:  1,
			infos:  map[string]lfmTrackInfo{"A Very Long Song Title - Live - 2023": {Name: "A Very Long Song Title - Live - 2023", Artist: "Bakar", Duration: 213, Playcount: 10000}},
		},
		{
			name:   "different remix artists do not match",
			track:  source.Track{Library: "ytm", ID: "4", Artist: "Bakar", Title: "Song (DJ One Remix)", Duration: 213},
			search: []catalogTrack{{Name: "Song (DJ Two Remix)", Artist: "Bakar", Popularity: 10000}},
			total:  1,
		},
		{
			name:   "conflicting featured guests do not match",
			track:  source.Track{Library: "ytm", ID: "5", Artist: "Justice", Title: "Song (feat. Guest One)", Duration: 200},
			search: []catalogTrack{{Name: "Song (feat. Guest Two)", Artist: "Justice", Popularity: 10000}},
			total:  1,
		},
		{
			name:  "ambiguous competing uncorroborated featured versions",
			track: source.Track{Library: "ytm", ID: "6", Artist: "Justice", Title: "Song", Duration: 200},
			search: []catalogTrack{
				{Name: "Song (feat. Guest One)", Artist: "Justice", Popularity: 10000},
				{Name: "Song (feat. Guest Two)", Artist: "Justice", Popularity: 9000},
			},
			total: 2,
		},
		{
			name:  "ambiguous title-only with multiple artists",
			track: source.Track{Library: "ytm", ID: "7", Artist: "Random Uploads", Title: "Hell N Back", Duration: 213},
			search: []catalogTrack{
				{Name: "Hell N Back", Artist: "Bakar", Popularity: 500000},
				{Name: "Hell N Back", Artist: "Other Artist", Popularity: 1000},
			},
			total: 2,
		},
		{
			name:   "title-only requires Last.fm duration corroboration",
			track:  source.Track{Library: "ytm", ID: "8", Artist: "Random Uploads", Title: "Unique Song", Duration: 213},
			search: []catalogTrack{{Name: "Unique Song", Artist: "Bakar", Popularity: 50000}},
			total:  1,
			infos:  map[string]lfmTrackInfo{"Unique Song": {Name: "Unique Song", Artist: "Bakar", Duration: 0, Playcount: 50000}},
		},
		{
			name:   "title-only matches when unique, complete and duration agrees",
			track:  source.Track{Library: "ytm", ID: "9", Artist: "Random Uploads", Title: "Unique Song", Duration: 213},
			search: []catalogTrack{{Name: "Unique Song", Artist: "Bakar", Popularity: 50000}},
			total:  1,
			infos:  map[string]lfmTrackInfo{"Unique Song": {Name: "Unique Song", Artist: "Bakar", Duration: 214, Playcount: 50000}},
			want:   "Unique Song",
		},
		{
			name:   "duration far off rejects reported artist match",
			track:  source.Track{Library: "ytm", ID: "10", Artist: "Bakar", Title: "Hell N Back", Duration: 320},
			search: []catalogTrack{{Name: "Hell N Back", Artist: "Bakar", Popularity: 500000}},
			total:  1,
			infos:  map[string]lfmTrackInfo{"Hell N Back": {Name: "Hell N Back", Artist: "Bakar", Duration: 213, Playcount: 500000}},
		},
		{
			name:   "partial artist prefix never matches",
			track:  source.Track{Library: "ytm", ID: "11", Artist: "Just", Title: "Hell N Back", Duration: 213},
			search: []catalogTrack{{Name: "Hell N Back", Artist: "Justice", Popularity: 500000}},
			total:  50, // truncated title-only search cannot corroborate tier 0 either
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fc := &fakeCatalog{
				search: func(track, artist string) ([]catalogTrack, int64, int, int) {
					return c.search, c.total, 0, 0
				},
				info: func(artist, track string) (lfmTrackInfo, bool, int, int) {
					if info, ok := c.infos[track]; ok {
						return info, true, 0, 0
					}
					return lfmTrackInfo{}, false, 0, 0
				},
			}
			srv := &serverSource{localSource: localSource{"ytm"}}
			svc := newCanonicalService(t, libs{"ytm": srv}, fc, t.TempDir())
			require.NoError(t, svc.SetLibraryMatch("ytm", true))

			svc.report(c.track, true, time.Time{})
			svc.report(c.track, false, time.Unix(1700000000, 0))
			fm, lb := fc.take()
			if c.want == "" {
				assert.Empty(t, fm)
				assert.Empty(t, lb)
				assert.Zero(t, svc.Status().Queued, "definitive misses are not queued")
				assert.Equal(t, []string{c.track.ID}, srv.taken(), "library server scrobbling is unaffected")
			} else {
				require.Len(t, fm, 2)
				assert.Equal(t, c.want, fm[1].Track)
				require.Len(t, lb, 2)
				assert.Equal(t, c.want, lb[1].Track)
			}
		})
	}
}

func TestCanonicalProError33FallsBackToDeezer(t *testing.T) {
	s := testenv.NewSteps(t)
	ctx := context.Background()
	fc := &fakeCatalog{
		search: func(track, artist string) ([]catalogTrack, int64, int, int) {
			return nil, 0, lastFMProRequired, http.StatusForbidden
		},
		deezer: func(query string) ([]catalogTrack, int64, int, int) {
			switch {
			case strings.Contains(query, "VALORANT"):
				return []catalogTrack{
					{Name: "my lawyer said don't", Artist: "VALORANT", Album: "my lawyer said don't", Duration: 133, Popularity: 400000},
				}, 1, 0, 0
			case query == "K/DA GIRLS":
				// Structured query missed slash in K/DA; plain fallback succeeds.
				return []catalogTrack{
					{Name: "GIRLS", Artist: "K/DA", Album: "ALL OUT", Duration: 223, Popularity: 650000},
				}, 1, 0, 0
			}
			return nil, 0, 0, 0
		},
	}
	svc := newCanonicalService(t, libs{"ytm": localSource{"ytm"}}, fc, t.TempDir())
	require.NoError(s, svc.SetLibraryMatch("ytm", true))

	s.Step("error 33 immediately falls back to Deezer for both scrobbling and MatchTrack")
	tr1 := source.Track{
		Library: "ytm", ID: "t1", Artist: "VALORANT, 8AE",
		Artists: []source.ArtistRef{{Name: "VALORANT"}, {Name: "8AE"}},
		Title:   "my lawyer said don't", Duration: 133,
	}
	svc.report(tr1, false, time.Unix(1700000000, 0))
	fm, lb := fc.take()
	require.Len(s, fm, 1)
	require.Len(s, lb, 1)
	assert.Equal(s, "VALORANT", fm[0].Artist)
	assert.Equal(s, "my lawyer said don't", fm[0].Track)
	assert.Equal(s, "VALORANT", lb[0].Artist)

	artist, title, album, ok := svc.MatchTrack(ctx, tr1)
	require.True(s, ok)
	assert.Equal(s, "VALORANT", artist)
	assert.Equal(s, "my lawyer said don't", title)
	assert.Equal(s, "my lawyer said don't", album)
	assert.Equal(s, 1, fc.searchCalls, "caches error 33 for this key")
	assert.Equal(s, 1, fc.deezerCalls, "MatchTrack reuses Deezer cache entry")

	s.Step("subsequent tracks go straight to Deezer and handle slashes in artist names")
	tr2 := source.Track{
		Library: "ytm", ID: "t2", Artist: "K/DA, DJ Sona, League of Legends",
		Artists: []source.ArtistRef{{Name: "K/DA"}, {Name: "DJ Sona"}, {Name: "League of Legends"}},
		Title:   "GIRLS (feat. Sorana & Royal & the Serpent)", Duration: 223,
	}
	artist, title, album, ok = svc.MatchTrack(ctx, tr2)
	require.True(s, ok)
	assert.Equal(s, "K/DA", artist)
	assert.Equal(s, "GIRLS", title)
	assert.Equal(s, "ALL OUT", album)
	assert.Equal(s, 1, fc.searchCalls, "did not re-hit Last.fm after error 33")

	s.Step("connecting a new Last.fm Pro key clears error 33 and resumes Last.fm lookups")
	fc.search = func(track, artist string) ([]catalogTrack, int64, int, int) {
		return []catalogTrack{{Name: "Canonical", Artist: "Bakar", Popularity: 1000}}, 1, 0, 0
	}
	fc.info = func(artist, track string) (lfmTrackInfo, bool, int, int) {
		return lfmTrackInfo{Name: "Canonical", Artist: "Bakar", Album: "Album", Playcount: 5000}, true, 0, 0
	}
	_, err := svc.StartLastFM(ctx, "new-pro-key", "new-secret")
	require.NoError(s, err)
	require.NoError(s, svc.FinishLastFM(ctx))
	svc.report(source.Track{Library: "ytm", ID: "t3", Artist: "Bakar", Title: "Canonical (Official Audio)"}, false, time.Unix(1700000200, 0))
	fm, _ = fc.take()
	require.Len(s, fm, 1)
	assert.Equal(s, "Canonical", fm[0].Track)
	assert.Equal(s, "Album", fm[0].Album)
	assert.Equal(s, 2, fc.searchCalls)
}

func TestCanonicalTransientLookupQueuesAndReplaysCanonically(t *testing.T) {
	s := testenv.NewSteps(t)
	dir := t.TempDir()
	fc := &fakeCatalog{
		search: func(track, artist string) ([]catalogTrack, int64, int, int) {
			return nil, 0, 29, http.StatusTooManyRequests
		},
	}
	l := libs{"ytm": localSource{"ytm"}}
	svc := newCanonicalService(t, l, fc, dir)
	require.NoError(s, svc.SetLibraryMatch("ytm", true))

	s.Step("rate-limited lookup skips now playing and queues played with original timestamp")
	playedAt := time.Unix(1700000555, 0)
	tr := source.Track{Library: "ytm", ID: "v1", Artist: "Uploader", Title: "Bakar - Hell N Back (Official Video)", Duration: 213}
	svc.report(tr, true, time.Time{})
	svc.report(tr, false, playedAt)
	fm, lb := fc.take()
	assert.Empty(s, fm)
	assert.Empty(s, lb)
	require.Equal(s, 2, svc.Status().Queued, "queued for both Last.fm and ListenBrainz")

	s.Step("flush resolves once, persists canonical match when delivery fails, then delivers without re-searching")
	fc.mu.Lock()
	fc.scrobbleDown = true
	fc.search = func(track, artist string) ([]catalogTrack, int64, int, int) {
		return []catalogTrack{{Name: "Hell N Back", Artist: "Bakar", Popularity: 500000}}, 1, 0, 0
	}
	fc.info = func(artist, track string) (lfmTrackInfo, bool, int, int) {
		return lfmTrackInfo{Name: "Hell N Back", Artist: "Bakar", Album: "Will You Be My Yellow?", Duration: 213, Playcount: 4200000}, true, 0, 0
	}
	fc.mu.Unlock()
	svc.Flush()
	require.Equal(s, 2, svc.Status().Queued)

	// Simulate restart: new service has an empty in-memory cache, yet queued
	// items carry Matched: true so no read lookup is needed on replay.
	fc.mu.Lock()
	fc.scrobbleDown = false
	beforeSearch := fc.searchCalls
	fc.mu.Unlock()

	restarted := New(context.Background(), Config{
		ConfigDir: dir, StateDir: dir, Libraries: l, Secrets: secrets(t, dir),
		Publish: func(string, any) {}, HTTP: &http.Client{Transport: inProcess{fc.handler()}},
		ListenBrainzURL: "http://lb.example", LastFMURL: "http://fm.example/2.0/", LastFMAuthURL: "https://auth.example/",
		DeezerURL: "http://dz.example/search/track",
	})
	assert.Eventually(s, func() bool { return restarted.Status().Queued == 0 }, testenv.Wait, 10*time.Millisecond)
	fm, lb = fc.take()
	require.Len(s, fm, 1)
	require.Len(s, lb, 1)
	assert.Equal(s, "Bakar", fm[0].Artist)
	assert.Equal(s, "Hell N Back", fm[0].Track)
	assert.Equal(s, "Will You Be My Yellow?", fm[0].Album)
	assert.Equal(s, "1700000555", fm[0].Timestamp)
	assert.Equal(s, "Hell N Back", lb[0].Track)
	assert.Equal(s, beforeSearch, fc.searchCalls, "canonical snapshot persisted across restart")
}

func TestMatchTrackDeduplicatesConcurrentLookups(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	fc := &fakeCatalog{
		search: func(track, artist string) ([]catalogTrack, int64, int, int) {
			close(started)
			<-release
			return []catalogTrack{{Name: "Hell N Back", Artist: "Bakar", Popularity: 500000}}, 1, 0, 0
		},
		info: func(artist, track string) (lfmTrackInfo, bool, int, int) {
			return lfmTrackInfo{Name: "Hell N Back", Artist: "Bakar", Album: "Will You Be My Yellow?", Duration: 213, Playcount: 4200000}, true, 0, 0
		},
	}
	svc := newCanonicalService(t, libs{"ytm": localSource{"ytm"}}, fc, t.TempDir())
	require.NoError(t, svc.SetLibraryMatch("ytm", true))

	tr := source.Track{Library: "ytm", ID: "v1", Artist: "Uploader", Title: "Bakar - Hell N Back (Official Video)", Duration: 213}
	type res struct {
		artist, title, album string
		ok                   bool
	}
	ch := make(chan res, 2)
	go func() {
		a, ti, al, ok := svc.MatchTrack(context.Background(), tr)
		ch <- res{a, ti, al, ok}
	}()
	<-started
	go func() {
		a, ti, al, ok := svc.MatchTrack(context.Background(), tr)
		ch <- res{a, ti, al, ok}
	}()
	// Give the second caller a moment to attach to the in-flight lookup.
	time.Sleep(15 * time.Millisecond)
	close(release)

	for range 2 {
		r := <-ch
		assert.True(t, r.ok)
		assert.Equal(t, "Bakar", r.artist)
		assert.Equal(t, "Hell N Back", r.title)
		assert.Equal(t, "Will You Be My Yellow?", r.album)
	}
	assert.Equal(t, 1, fc.searchCalls)
	assert.Equal(t, 1, fc.infoCalls)

	// Unmatched library returns false with no API call.
	_, _, _, ok := svc.MatchTrack(context.Background(), source.Track{Library: "other", ID: "v2", Title: "Song"})
	assert.False(t, ok)
	assert.Equal(t, 1, fc.searchCalls)
}
