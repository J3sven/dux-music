package scrobble

import (
	"cmp"
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"github.com/duxlabs-dev/dux-music/core/internal/source"
)

const (
	searchLimit       = 30
	maxInfoLookups    = 3
	maxCanonicalTag   = 512
	matchCacheEntries = 512
	// A runner-up search candidate is only fetched via track.getInfo when its
	// listeners are at least this fraction of the top candidate's.
	runnerUpShare = 0.2
)

var (
	errNoMatch   = permanentError{errors.New("no matching canonical track found")}
	errAmbiguous = permanentError{errors.New("ambiguous canonical track match")}
)

// catalogTrack is one search candidate from Last.fm or Deezer.
type catalogTrack struct {
	Name       string
	Artist     string
	Album      string
	Duration   float64 // seconds; 0 when search endpoint does not provide it
	Popularity int64   // Last.fm listeners or Deezer rank
}

// lfmTrackInfo is the metadata returned by Last.fm's track.getInfo.
type lfmTrackInfo struct {
	Name      string
	Artist    string
	Album     string
	Duration  float64 // seconds; 0 when unknown
	Listeners int64
	Playcount int64
}

// sanitizeTag rejects control characters and bounds length on external Last.fm tags.
func sanitizeTag(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > maxCanonicalTag {
		return "", false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return "", false
		}
	}
	return s, true
}

func parseFlexInt(raw json.RawMessage) int64 {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return 0
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		var text string
		if json.Unmarshal(raw, &text) != nil {
			return 0
		}
		s = strings.TrimSpace(text)
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

func (f lastFM) searchTracks(ctx context.Context, apiKey, track, artist string, limit int) ([]catalogTrack, int64, error) {
	p := url.Values{"method": {"track.search"}, "track": {track}, "limit": {strconv.Itoa(limit)}}
	if artist != "" {
		p.Set("artist", artist)
	}
	var out struct {
		Results struct {
			Total        json.RawMessage `json:"opensearch:totalResults"`
			TrackMatches json.RawMessage `json:"trackmatches"`
		} `json:"results"`
	}
	if err := f.read(ctx, apiKey, p, &out); err != nil {
		return nil, 0, err
	}
	total := parseFlexInt(out.Results.Total)
	trimmed := strings.TrimSpace(string(out.Results.TrackMatches))
	if trimmed == "" || trimmed[0] != '{' {
		return nil, total, nil
	}
	var matches struct {
		Track json.RawMessage `json:"track"`
	}
	if json.Unmarshal(out.Results.TrackMatches, &matches) != nil {
		return nil, total, nil
	}
	rawTrack := strings.TrimSpace(string(matches.Track))
	if rawTrack == "" || rawTrack == "null" || rawTrack == `""` {
		return nil, total, nil
	}
	type rawItem struct {
		Name      string          `json:"name"`
		Artist    string          `json:"artist"`
		Listeners json.RawMessage `json:"listeners"`
	}
	var items []rawItem
	switch rawTrack[0] {
	case '[':
		if err := json.Unmarshal(matches.Track, &items); err != nil {
			return nil, total, err
		}
	case '{':
		var single rawItem
		if err := json.Unmarshal(matches.Track, &single); err != nil {
			return nil, total, err
		}
		items = []rawItem{single}
	}
	tracks := make([]catalogTrack, 0, len(items))
	for _, it := range items {
		name, okN := sanitizeTag(it.Name)
		art, okA := sanitizeTag(it.Artist)
		if !okN || !okA {
			continue
		}
		tracks = append(tracks, catalogTrack{
			Name:       name,
			Artist:     art,
			Popularity: parseFlexInt(it.Listeners),
		})
	}
	return tracks, total, nil
}

func (f lastFM) trackInfo(ctx context.Context, apiKey, artist, track string) (lfmTrackInfo, bool, error) {
	p := url.Values{
		"method":      {"track.getInfo"},
		"artist":      {artist},
		"track":       {track},
		"autocorrect": {"1"},
	}
	var out struct {
		Track *struct {
			Name      string          `json:"name"`
			Duration  json.RawMessage `json:"duration"`
			Listeners json.RawMessage `json:"listeners"`
			Playcount json.RawMessage `json:"playcount"`
			Artist    json.RawMessage `json:"artist"`
			Album     *struct {
				Title string `json:"title"`
			} `json:"album"`
		} `json:"track"`
	}
	err := f.read(ctx, apiKey, p, &out)
	if err != nil {
		var fe lastFMError
		if errors.As(err, &fe) && fe.code == lastFMInvalidParams {
			return lfmTrackInfo{}, false, nil
		}
		return lfmTrackInfo{}, false, err
	}
	if out.Track == nil {
		return lfmTrackInfo{}, false, nil
	}
	name, okN := sanitizeTag(out.Track.Name)
	artistName := parseArtistField(out.Track.Artist)
	art, okA := sanitizeTag(artistName)
	if !okN || !okA {
		return lfmTrackInfo{}, false, nil
	}
	album := ""
	if out.Track.Album != nil {
		if a, ok := sanitizeTag(out.Track.Album.Title); ok {
			album = a
		}
	}
	durMs := parseFlexInt(out.Track.Duration)
	return lfmTrackInfo{
		Name:      name,
		Artist:    art,
		Album:     album,
		Duration:  float64(durMs) / 1000,
		Listeners: parseFlexInt(out.Track.Listeners),
		Playcount: parseFlexInt(out.Track.Playcount),
	}, true, nil
}

func parseArtistField(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if s == "" {
		return ""
	}
	if s[0] == '"' {
		var name string
		if json.Unmarshal(raw, &name) == nil {
			return name
		}
		return ""
	}
	var obj struct {
		Name string `json:"name"`
		Text string `json:"#text"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		if obj.Name != "" {
			return obj.Name
		}
		return obj.Text
	}
	return ""
}

// Text normalization and title parsing for canonical Last.fm matching.

var (
	canonicalReplacer = strings.NewReplacer(
		"Œ", "OE", "œ", "oe",
		"Æ", "AE", "æ", "ae",
		"Ø", "O", "ø", "o",
		"Ł", "L", "ł", "l",
		"ß", "ss",
		"đ", "d", "Đ", "D",
		"ı", "i",
		"’", "'", "‘", "'",
	)

	rePresentationSuffix = regexp.MustCompile(`(?i)\s+[|\-–—]\s+(?:youtube music|youtube|spotify)\s*$`)
	reTopicSuffix        = regexp.MustCompile(`(?i)\s+-\s+topic\s*$`)
	reBracketGroup       = regexp.MustCompile(`\([^()]*\)|\[[^\[\]]*\]|【[^【】]*】`)
	reFeatureCredit      = regexp.MustCompile(`(?i)^\s*(?:feat\.?|ft\.?|featuring)\s+(.+?)\s*$`)
	reBareFeature        = regexp.MustCompile(`(?i)^(.*[^\s(\[])\s+(?:feat\.?|ft\.?|featuring)\s+([^()\[\]]+)$`)
	reRemasterGroup      = regexp.MustCompile(`(?i)^(?:\d{4}\s+)?(?:digital(?:ly)?\s+)?remaster(?:ed)?(?:\s+version)?(?:\s+\d{4})?$`)
	reRemasterDash       = regexp.MustCompile(`(?i)\s+[-–—]\s+(?:\d{4}\s+)?(?:digital(?:ly)?\s+)?remaster(?:ed)?(?:\s+version)?(?:\s+\d{4})?\s*$`)
	reSoundtrackGroup    = regexp.MustCompile(`(?i)^from\s+.*(?:soundtrack|original score|motion picture|movie|film|series|musical).*$`)
	reVersionWord        = regexp.MustCompile(`(?i)\b(?:live|liveversion|acoustic|unplugged|remix(?:ed)?|rmx|radio\s+edit|extended|sped\s+up|nightcore|slowed|reverb|instrumental|karaoke|cover|demo|orchestral|dub|acapella|cappella|rework|re-?recorded|edit|mix|vip)\b`)
	reArtistSep          = regexp.MustCompile(`(?i)\b(?:feat|ft|featuring|x)\b`)
	reDashSep            = regexp.MustCompile(`\s+[-–—]\s+`)
)

var presentationGroups = map[string]bool{
	"official video":       true,
	"official music video": true,
	"official audio":       true,
	"official visualizer":  true,
	"official visualiser":  true,
	"official lyric video": true,
	"music video":          true,
	"lyrics":               true,
	"lyric video":          true,
	"visualizer":           true,
	"visualiser":           true,
	"audio":                true,
	"hd":                   true,
	"hq":                   true,
	"4k":                   true,
	"explicit":             true,
	"official":             true,
}

func normalizeSearchText(s string) string {
	s = canonicalReplacer.Replace(s)
	var b strings.Builder
	var base rune
	for _, r := range norm.NFKD.String(s) {
		if unicode.Is(unicode.Mn, r) {
			if unicode.In(base, unicode.Latin, unicode.Greek) || base == 'е' && r == '\u0308' {
				continue
			}
		} else {
			base = unicode.ToLower(r)
			r = base
		}
		b.WriteRune(r)
	}
	folded := strings.ReplaceAll(norm.NFC.String(b.String()), "&", " and ")
	return strings.Join(strings.FieldsFunc(folded, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r) && !unicode.IsMark(r)
	}), " ")
}

func cleanTopicArtist(artist string) string {
	return strings.TrimSpace(reTopicSuffix.ReplaceAllString(strings.TrimSpace(artist), ""))
}

func bracketInner(group string) string {
	runes := []rune(group)
	if len(runes) < 2 {
		return ""
	}
	return string(runes[1 : len(runes)-1])
}

func hasPresentationNoise(title string) bool {
	if rePresentationSuffix.MatchString(strings.TrimSpace(title)) {
		return true
	}
	for _, g := range reBracketGroup.FindAllString(title, -1) {
		if presentationGroups[normalizeSearchText(bracketInner(g))] {
			return true
		}
	}
	return false
}

func cleanPresentationTitle(title string) string {
	s := rePresentationSuffix.ReplaceAllString(strings.TrimSpace(title), "")
	s = reBracketGroup.ReplaceAllStringFunc(s, func(g string) string {
		if presentationGroups[normalizeSearchText(bracketInner(g))] {
			return ""
		}
		return g
	})
	return strings.TrimSpace(strings.Join(strings.Fields(s), " "))
}

// stripEditionNoise removes remaster and soundtrack brackets for comparison and
// search queries while leaving recording-changing version descriptors intact.
func stripEditionNoise(title string) string {
	s := reRemasterDash.ReplaceAllString(strings.TrimSpace(title), "")
	s = reBracketGroup.ReplaceAllStringFunc(s, func(g string) string {
		inner := strings.TrimSpace(bracketInner(g))
		if reRemasterGroup.MatchString(inner) || reSoundtrackGroup.MatchString(inner) {
			return ""
		}
		return g
	})
	return strings.TrimSpace(strings.Join(strings.Fields(s), " "))
}

// splitFeatureTitle strips explicit feat./ft./featuring credits from a title
// and returns the remaining base title plus the raw feature credit text(s).
func splitFeatureTitle(title string) (string, []string) {
	var credits []string
	s := reBracketGroup.ReplaceAllStringFunc(title, func(g string) string {
		m := reFeatureCredit.FindStringSubmatch(bracketInner(g))
		if m == nil {
			return g
		}
		credits = append(credits, strings.TrimSpace(m[1]))
		return ""
	})
	s = strings.TrimSpace(s)
	if m := reBareFeature.FindStringSubmatch(s); m != nil {
		s = strings.TrimSpace(m[1])
		credits = append(credits, strings.TrimSpace(m[2]))
	}
	return strings.TrimSpace(strings.Join(strings.Fields(s), " ")), credits
}

func versionDescriptors(title string) []string {
	var groups []string
	for _, g := range reBracketGroup.FindAllString(title, -1) {
		inner := strings.TrimSpace(bracketInner(g))
		if reRemasterGroup.MatchString(inner) || reSoundtrackGroup.MatchString(inner) || reFeatureCredit.MatchString(inner) {
			continue
		}
		if reVersionWord.MatchString(inner) {
			groups = append(groups, inner)
		}
	}
	parts := reDashSep.Split(title, -1)
	for i := 1; i < len(parts); i++ {
		if reRemasterGroup.MatchString(strings.TrimSpace(parts[i])) {
			continue
		}
		if reVersionWord.MatchString(parts[i]) {
			groups = append(groups, strings.Join(parts[i:], " - "))
			break
		}
	}
	if len(groups) == 0 {
		return nil
	}
	out := make([]string, 0, len(groups))
	for _, g := range groups {
		if n := normalizeSearchText(g); n != "" {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

type interpretation struct {
	key            string
	title          string
	embeddedArtist string
}

func rawInterpretations(title string) []interpretation {
	cleaned := cleanPresentationTitle(title)
	if normalizeSearchText(cleaned) == "" {
		return nil
	}
	if loc := reDashSep.FindStringIndex(cleaned); loc != nil {
		left := strings.TrimSpace(cleaned[:loc[0]])
		right := strings.TrimSpace(cleaned[loc[1]:])
		if normalizeSearchText(left) != "" && normalizeSearchText(right) != "" &&
			!reVersionWord.MatchString(right) && !reRemasterGroup.MatchString(right) {
			return []interpretation{
				{key: "split", title: right, embeddedArtist: left},
				{key: "unsplit", title: cleaned},
			}
		}
	}
	return []interpretation{{key: "unsplit", title: cleaned}}
}

func rawArtistList(li Listen) []string {
	var out []string
	add := func(s string) {
		if s = cleanTopicArtist(s); s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	add(li.Artist)
	if li.Credit != "" {
		add(li.Credit)
		for _, part := range strings.Split(li.Credit, ",") {
			add(part)
		}
	}
	return out
}

func artistMatchesAny(candidate string, rawArtists []string, rawCredit string) bool {
	cand := normalizeSearchText(cleanTopicArtist(candidate))
	if cand == "" {
		return false
	}
	candFlat := normalizeSearchText(reArtistSep.ReplaceAllString(cleanTopicArtist(candidate), " "))
	for _, a := range rawArtists {
		if cand == normalizeSearchText(a) {
			return true
		}
		if flat := normalizeSearchText(reArtistSep.ReplaceAllString(a, " ")); flat != "" && candFlat == flat {
			return true
		}
	}
	if rawCredit != "" {
		if flat := normalizeSearchText(reArtistSep.ReplaceAllString(rawCredit, " ")); flat != "" && candFlat == flat {
			return true
		}
	}
	return false
}

// featureTokens splits feature credit text into normalized words for checking
// whether two feature credits agree or corroborate a multi-artist credit.
func featureTokens(credits []string) []string {
	joined := normalizeSearchText(strings.Join(credits, " "))
	if joined == "" {
		return nil
	}
	var out []string
	for _, w := range strings.Fields(joined) {
		if w == "and" || w == "feat" || w == "ft" || w == "featuring" || w == "x" {
			continue
		}
		out = append(out, w)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func featuresCorroboratedByCredit(candCredits []string, rawCredit string) bool {
	if len(candCredits) == 0 || rawCredit == "" {
		return false
	}
	creditNorm := " " + normalizeSearchText(rawCredit) + " "
	for _, credit := range candCredits {
		// Split on commas or " & " / " and " loosely to see if any credited guest
		// is named in rawCredit (e.g. "Tame Impala" in "Justice, Tame Impala, SZA").
		for _, part := range strings.Split(credit, ",") {
			p := normalizeSearchText(part)
			if len(p) >= 2 && strings.Contains(creditNorm, " "+p+" ") {
				return true
			}
		}
	}
	return false
}

// stringSimilarity computes 2*LCS/(len(a)+len(b)) over runes, matching Python's
// difflib.SequenceMatcher ratio closely for typo tolerance on long titles.
func stringSimilarity(a, b string) float64 {
	if a == b {
		return 1
	}
	ra, rb := []rune(a), []rune(b)
	if len(ra) == 0 || len(rb) == 0 {
		return 0
	}
	if len(ra) < len(rb) {
		ra, rb = rb, ra
	}
	prev := make([]int, len(rb)+1)
	curr := make([]int, len(rb)+1)
	for i := 1; i <= len(ra); i++ {
		for j := 1; j <= len(rb); j++ {
			if ra[i-1] == rb[j-1] {
				curr[j] = prev[j-1] + 1
			} else {
				curr[j] = max(prev[j], curr[j-1])
			}
		}
		prev, curr = curr, prev
		clear(curr)
	}
	return 2 * float64(prev[len(rb)]) / float64(len(ra)+len(rb))
}

func durationWithin(rawDur, candDur float64, minSec, ratio float64) bool {
	if rawDur <= 0 || candDur <= 0 {
		return true
	}
	return math.Abs(rawDur-candDur) <= max(minSec, ratio*candDur)
}

type scoredCandidate struct {
	track      catalogTrack
	tier       int // 2: embedded artist, 1: reported artist, 0: title only
	exact      bool
	sim        float64
	normArtist string
	normBase   string
	featKey    string // normalized feature signature; empty when no feat. credit
	featCorrob bool
}

// MatchTrack returns Last.fm's most scrobbled artist, title and album for t
// when canonical tag matching is enabled for t's library. Callers such as
// Discord Rich Presence share the scrobbler's cache and in-flight lookups.
func (s *Service) MatchTrack(ctx context.Context, t source.Track) (artist, title, album string, ok bool) {
	if t.Title == "" || !s.matchesLibrary(t.Library) {
		return "", "", "", false
	}
	resolved, err := s.resolveCanonical(ctx, listenOf(t, time.Time{}))
	if err != nil || !resolved.Matched {
		return "", "", "", false
	}
	return resolved.Artist, resolved.Title, resolved.Album, true
}

// resolveCanonical looks up li on Last.fm (falling back to Deezer's public
// catalog when the Last.fm key is non-Pro or missing) and returns a Listen
// carrying the canonical artist, title and album for that recording.
func (s *Service) resolveCanonical(ctx context.Context, li Listen) (Listen, error) {
	if li.Matched {
		return li, nil
	}
	apiKey := ""
	useDeezer := true
	if k, err := s.apiKeys(); err == nil && !s.isProDenied(k.key) {
		apiKey = k.key
		useDeezer = false
	}
	cacheScope := apiKey
	if useDeezer {
		cacheScope = "deezer"
	}
	key := newMatchKey(cacheScope, li)
	if entry, ok := s.matchCache.get(key); ok {
		if entry.err != nil {
			return li, entry.err
		}
		return applyCanonical(li, entry.artist, entry.title, entry.album), nil
	}

	// Deduplicate simultaneous lookups for the same track (e.g. NowPlaying and
	// Discord Rich Presence both reacting to the same track start).
	call, leader := s.matchCache.acquire(key)
	if leader {
		defer s.matchCache.release(key, call)
		cacheKey := key
		var resolved Listen
		var lookupErr error
		if useDeezer {
			resolved, lookupErr = s.lookupDeezer(s.ctx, li)
		} else {
			resolved, lookupErr = s.lookupCanonical(s.ctx, apiKey, li)
			if errors.Is(lookupErr, errProRequired) {
				s.noteProDenied(apiKey)
				cacheKey = newMatchKey("deezer", li)
				resolved, lookupErr = s.lookupDeezer(s.ctx, li)
			}
		}
		if lookupErr != nil {
			if permanent(lookupErr) {
				s.matchCache.put(cacheKey, matchEntry{err: lookupErr})
			}
			call.err = lookupErr
		} else {
			entry := matchEntry{artist: resolved.Artist, title: resolved.Title, album: resolved.Album}
			s.matchCache.put(cacheKey, entry)
			call.entry = entry
		}
		close(call.done)
	} else {
		select {
		case <-call.done:
		case <-ctx.Done():
			return li, ctx.Err()
		}
	}
	if call.err != nil {
		return li, call.err
	}
	return applyCanonical(li, call.entry.artist, call.entry.title, call.entry.album), nil
}

func applyCanonical(li Listen, artist, title, album string) Listen {
	li.Artist = artist
	// Clear multi-artist raw credit so ListenBrainz submits the canonical artist too.
	li.Credit = ""
	li.Title = title
	if album != "" {
		li.Album = album
	}
	li.Matched = true
	return li
}

func (s *Service) lookupCanonical(ctx context.Context, apiKey string, li Listen) (Listen, error) {
	interps := rawInterpretations(li.Title)
	if len(interps) == 0 {
		return li, errNoMatch
	}
	rawArtists := rawArtistList(li)
	primaryArtist := ""
	if len(rawArtists) > 0 {
		primaryArtist = rawArtists[0]
	}

	type searchQuery struct {
		title  string
		artist string
	}
	var seenQueries []searchQuery
	pool := map[string]catalogTrack{}
	// titleOnlyComplete records whether a title-only search returned the full result set.
	titleOnlyComplete := map[string]bool{}

	runSearch := func(title, artist string) (int, error) {
		q := searchQuery{title: strings.TrimSpace(title), artist: strings.TrimSpace(artist)}
		if q.title == "" || slices.Contains(seenQueries, q) {
			return 0, nil
		}
		seenQueries = append(seenQueries, q)
		items, total, err := s.fm.searchTracks(ctx, apiKey, q.title, q.artist, searchLimit)
		if err != nil {
			return 0, err
		}
		if q.artist == "" {
			titleOnlyComplete[normalizeSearchText(q.title)] = total <= int64(len(items))
		}
		for _, it := range items {
			k := normalizeSearchText(it.Artist) + "\x00" + normalizeSearchText(it.Name)
			if prev, ok := pool[k]; !ok || it.Popularity > prev.Popularity {
				pool[k] = it
			}
		}
		return len(items), nil
	}

	preferred := interps[0]
	prefQueryTitle := queryTitleFor(preferred.title)
	prefArtist := preferred.embeddedArtist
	if prefArtist == "" {
		prefArtist = primaryArtist
	}
	if prefArtist != "" {
		if _, err := runSearch(prefQueryTitle, prefArtist); err != nil {
			return li, err
		}
	}

	// Evaluate artist-matched candidates first; only broaden queries when needed.
	scored := scoreCandidates(li, interps, rawArtists, pool, titleOnlyComplete)
	hasArtistMatch := slices.ContainsFunc(scored, func(c scoredCandidate) bool { return c.tier > 0 })

	if !hasArtistMatch && len(interps) > 1 && primaryArtist != "" {
		if _, err := runSearch(queryTitleFor(interps[1].title), primaryArtist); err != nil {
			return li, err
		}
		scored = scoreCandidates(li, interps, rawArtists, pool, titleOnlyComplete)
		hasArtistMatch = slices.ContainsFunc(scored, func(c scoredCandidate) bool { return c.tier > 0 })
	}

	if !hasArtistMatch {
		if _, err := runSearch(prefQueryTitle, ""); err != nil {
			return li, err
		}
		if len(interps) > 1 {
			if _, err := runSearch(queryTitleFor(interps[1].title), ""); err != nil {
				return li, err
			}
		}
		scored = scoreCandidates(li, interps, rawArtists, pool, titleOnlyComplete)
	}

	// If track.search missed due to index quirks (e.g. punctuation/diacritics),
	// try one direct track.getInfo lookup when we have an artist.
	if len(scored) == 0 && prefArtist != "" {
		info, found, err := s.fm.trackInfo(ctx, apiKey, prefArtist, preferred.title)
		if err != nil {
			return li, err
		}
		if found && (info.Listeners > 0 || info.Playcount > 0) && !hasPresentationNoise(info.Name) {
			directPool := map[string]catalogTrack{
				"direct": {Name: info.Name, Artist: info.Artist, Popularity: max(info.Listeners, info.Playcount)},
			}
			directScored := scoreCandidates(li, interps, rawArtists, directPool, titleOnlyComplete)
			if len(directScored) == 1 && directScored[0].tier > 0 && durationWithin(li.Duration, info.Duration, 30, 0.15) {
				return applyCanonical(li, info.Artist, info.Name, info.Album), nil
			}
		}
		return li, errNoMatch
	}

	if len(scored) == 0 {
		return li, errNoMatch
	}

	// Keep only the highest artist-corroboration tier.
	bestTier := 0
	for _, c := range scored {
		bestTier = max(bestTier, c.tier)
	}
	scored = slices.DeleteFunc(scored, func(c scoredCandidate) bool { return c.tier < bestTier })

	// When raw credits corroborate a candidate's featured guests, drop
	// candidates carrying different uncorroborated featured guests.
	if slices.ContainsFunc(scored, func(c scoredCandidate) bool { return c.featCorrob }) {
		scored = slices.DeleteFunc(scored, func(c scoredCandidate) bool {
			return c.featKey != "" && !c.featCorrob
		})
	}

	// Ambiguity guards before selecting the most-scrobbled variant.
	if err := checkAmbiguity(li, scored, bestTier); err != nil {
		return li, err
	}

	// Rank matching variants by Last.fm listeners descending, then fetch
	// track.getInfo for top contenders to compare exact global playcounts and
	// retrieve canonical album + duration.
	slices.SortStableFunc(scored, func(a, b scoredCandidate) int {
		return cmp.Or(
			cmp.Compare(b.track.Popularity, a.track.Popularity),
			cmp.Compare(b.sim, a.sim),
			strings.Compare(a.track.Artist, b.track.Artist),
			strings.Compare(a.track.Name, b.track.Name),
		)
	})

	type resolvedOption struct {
		cand scoredCandidate
		info lfmTrackInfo
	}
	var options []resolvedOption
	topListeners := scored[0].track.Popularity
	checked := 0
	for _, c := range scored {
		if checked >= maxInfoLookups {
			break
		}
		// Skip tiny runner-ups once we already have a valid high-listener match.
		if len(options) > 0 && topListeners > 0 && float64(c.track.Popularity) < runnerUpShare*float64(topListeners) {
			break
		}
		checked++
		info, found, err := s.fm.trackInfo(ctx, apiKey, c.track.Artist, c.track.Name)
		if err != nil {
			return li, err
		}
		if !found || hasPresentationNoise(info.Name) {
			continue
		}
		if c.tier == 0 {
			// Title-only matches require duration corroboration.
			if li.Duration <= 0 || info.Duration <= 0 || !durationWithin(li.Duration, info.Duration, 10, 0.05) {
				continue
			}
		} else if !durationWithin(li.Duration, info.Duration, 30, 0.15) {
			continue
		}
		options = append(options, resolvedOption{cand: c, info: info})
	}
	if len(options) == 0 {
		return li, errNoMatch
	}

	rawAlbumNorm := normalizeSearchText(li.Album)
	slices.SortStableFunc(options, func(a, b resolvedOption) int {
		// Primary key: most scrobbled on Last.fm (global playcount, else listeners).
		aPlays, bPlays := a.info.Playcount, b.info.Playcount
		if aPlays == 0 {
			aPlays = max(a.info.Listeners, a.cand.track.Popularity)
		}
		if bPlays == 0 {
			bPlays = max(b.info.Listeners, b.cand.track.Popularity)
		}
		if c := cmp.Compare(bPlays, aPlays); c != 0 {
			return c
		}
		if c := cmp.Compare(b.info.Listeners, a.info.Listeners); c != 0 {
			return c
		}
		aAlbum := rawAlbumNorm != "" && normalizeSearchText(a.info.Album) == rawAlbumNorm
		bAlbum := rawAlbumNorm != "" && normalizeSearchText(b.info.Album) == rawAlbumNorm
		if aAlbum != bAlbum {
			if aAlbum {
				return -1
			}
			return 1
		}
		return cmp.Compare(durationDelta(li.Duration, a.info.Duration), durationDelta(li.Duration, b.info.Duration))
	})

	winner := options[0].info
	return applyCanonical(li, winner.Artist, winner.Name, winner.Album), nil
}

func deezerQuery(title, artist string) string {
	quote := func(v string) string {
		return `"` + strings.ReplaceAll(v, `"`, ` `) + `"`
	}
	if artist != "" {
		return "artist:" + quote(artist) + " track:" + quote(title)
	}
	return "track:" + quote(title)
}

func (s *Service) lookupDeezer(ctx context.Context, li Listen) (Listen, error) {
	interps := rawInterpretations(li.Title)
	if len(interps) == 0 {
		return li, errNoMatch
	}
	rawArtists := rawArtistList(li)
	primaryArtist := ""
	if len(rawArtists) > 0 {
		primaryArtist = rawArtists[0]
	}

	var seenQueries []string
	pool := map[string]catalogTrack{}
	titleOnlyComplete := map[string]bool{}

	runQuery := func(q, titleOnlyKey string) error {
		q = strings.TrimSpace(q)
		if q == "" || slices.Contains(seenQueries, q) {
			return nil
		}
		seenQueries = append(seenQueries, q)
		items, total, err := s.dz.searchTracks(ctx, q, searchLimit)
		if err != nil {
			return err
		}
		if titleOnlyKey != "" {
			titleOnlyComplete[titleOnlyKey] = total <= int64(len(items))
		}
		for _, it := range items {
			k := normalizeSearchText(it.Artist) + "\x00" + normalizeSearchText(it.Name) + "\x00" + normalizeSearchText(it.Album)
			if prev, ok := pool[k]; !ok || it.Popularity > prev.Popularity {
				pool[k] = it
			}
		}
		return nil
	}

	preferred := interps[0]
	prefQueryTitle := queryTitleFor(preferred.title)
	prefArtist := preferred.embeddedArtist
	if prefArtist == "" {
		prefArtist = primaryArtist
	}
	if prefArtist != "" {
		if err := runQuery(deezerQuery(prefQueryTitle, prefArtist), ""); err != nil {
			return li, err
		}
	}

	scored := scoreCandidates(li, interps, rawArtists, pool, titleOnlyComplete)
	hasArtistMatch := slices.ContainsFunc(scored, func(c scoredCandidate) bool { return c.tier > 0 })

	// Deezer's structured filter can miss slashes or punctuation in artist names
	// (e.g. "K/DA"); retry with a plain combined query before broadening further.
	if !hasArtistMatch && prefArtist != "" {
		if err := runQuery(prefArtist+" "+prefQueryTitle, ""); err != nil {
			return li, err
		}
		scored = scoreCandidates(li, interps, rawArtists, pool, titleOnlyComplete)
		hasArtistMatch = slices.ContainsFunc(scored, func(c scoredCandidate) bool { return c.tier > 0 })
	}

	if !hasArtistMatch && len(interps) > 1 && primaryArtist != "" {
		if err := runQuery(deezerQuery(queryTitleFor(interps[1].title), primaryArtist), ""); err != nil {
			return li, err
		}
		scored = scoreCandidates(li, interps, rawArtists, pool, titleOnlyComplete)
		hasArtistMatch = slices.ContainsFunc(scored, func(c scoredCandidate) bool { return c.tier > 0 })
	}

	if !hasArtistMatch {
		if err := runQuery(deezerQuery(prefQueryTitle, ""), normalizeSearchText(prefQueryTitle)); err != nil {
			return li, err
		}
		if len(interps) > 1 {
			t2 := queryTitleFor(interps[1].title)
			if err := runQuery(deezerQuery(t2, ""), normalizeSearchText(t2)); err != nil {
				return li, err
			}
		}
		scored = scoreCandidates(li, interps, rawArtists, pool, titleOnlyComplete)
	}

	// Filter by duration (Deezer always returns duration in seconds).
	scored = slices.DeleteFunc(scored, func(c scoredCandidate) bool {
		if c.tier == 0 {
			return li.Duration <= 0 || c.track.Duration <= 0 || !durationWithin(li.Duration, c.track.Duration, 10, 0.05)
		}
		return !durationWithin(li.Duration, c.track.Duration, 30, 0.15)
	})
	if len(scored) == 0 {
		return li, errNoMatch
	}

	bestTier := 0
	for _, c := range scored {
		bestTier = max(bestTier, c.tier)
	}
	scored = slices.DeleteFunc(scored, func(c scoredCandidate) bool { return c.tier < bestTier })

	if slices.ContainsFunc(scored, func(c scoredCandidate) bool { return c.featCorrob }) {
		scored = slices.DeleteFunc(scored, func(c scoredCandidate) bool {
			return c.featKey != "" && !c.featCorrob
		})
	}

	if err := checkAmbiguity(li, scored, bestTier); err != nil {
		return li, err
	}

	rawAlbumNorm := normalizeSearchText(li.Album)
	slices.SortStableFunc(scored, func(a, b scoredCandidate) int {
		if c := cmp.Compare(b.track.Popularity, a.track.Popularity); c != 0 {
			return c
		}
		aAlbum := rawAlbumNorm != "" && normalizeSearchText(a.track.Album) == rawAlbumNorm
		bAlbum := rawAlbumNorm != "" && normalizeSearchText(b.track.Album) == rawAlbumNorm
		if aAlbum != bAlbum {
			if aAlbum {
				return -1
			}
			return 1
		}
		return cmp.Or(
			cmp.Compare(durationDelta(li.Duration, a.track.Duration), durationDelta(li.Duration, b.track.Duration)),
			cmp.Compare(b.sim, a.sim),
		)
	})

	winner := scored[0].track
	return applyCanonical(li, winner.Artist, winner.Name, winner.Album), nil
}

func durationDelta(a, b float64) float64 {
	if a <= 0 || b <= 0 {
		return math.Inf(1)
	}
	return math.Abs(a - b)
}

func queryTitleFor(title string) string {
	base, _ := splitFeatureTitle(stripEditionNoise(title))
	if normalizeSearchText(base) != "" {
		return base
	}
	return title
}

func scoreCandidates(li Listen, interps []interpretation, rawArtists []string, pool map[string]catalogTrack, titleOnlyComplete map[string]bool) []scoredCandidate {
	var out []scoredCandidate
	for _, cand := range pool {
		if hasPresentationNoise(cand.Name) || reTopicSuffix.MatchString(cand.Artist) {
			continue
		}
		candClean := stripEditionNoise(cand.Name)
		candBase, candFeatures := splitFeatureTitle(candClean)
		candBaseNorm := normalizeSearchText(candBase)
		if candBaseNorm == "" {
			continue
		}
		candVersions := versionDescriptors(candBase)
		candFeatTokens := featureTokens(candFeatures)
		candFeatKey := strings.Join(candFeatTokens, " ")
		reported := artistMatchesAny(cand.Artist, rawArtists, li.Credit)
		featCorrob := featuresCorroboratedByCredit(candFeatures, li.Credit)

		var best *scoredCandidate
		for _, interp := range interps {
			rawClean := stripEditionNoise(interp.title)
			rawBase, rawFeatures := splitFeatureTitle(rawClean)
			rawBaseNorm := normalizeSearchText(rawBase)
			if rawBaseNorm == "" {
				continue
			}
			if !slices.Equal(versionDescriptors(rawBase), candVersions) {
				continue
			}
			embedded := interp.embeddedArtist != "" && artistMatchesAny(cand.Artist, []string{interp.embeddedArtist}, interp.embeddedArtist)
			tier := 0
			if embedded {
				tier = 2
			} else if reported {
				tier = 1
			}
			rawFeatTokens := featureTokens(rawFeatures)
			if len(rawFeatTokens) > 0 && len(candFeatTokens) > 0 && !slices.Equal(rawFeatTokens, candFeatTokens) {
				continue
			}
			if tier == 0 && (len(rawFeatTokens) > 0 || len(candFeatTokens) > 0) {
				continue
			}
			exact := rawBaseNorm == candBaseNorm
			sim := 1.0
			if !exact {
				if tier == 0 || len([]rune(rawBaseNorm)) < 8 {
					continue
				}
				sim = stringSimilarity(rawBaseNorm, candBaseNorm)
				if sim < 0.94 {
					continue
				}
			}
			if tier == 0 && !titleOnlyComplete[normalizeSearchText(queryTitleFor(interp.title))] {
				continue
			}
			sc := scoredCandidate{
				track:      cand,
				tier:       tier,
				exact:      exact,
				sim:        sim,
				normArtist: normalizeSearchText(cand.Artist),
				normBase:   candBaseNorm,
				featKey:    candFeatKey,
				featCorrob: featCorrob,
			}
			if best == nil || sc.tier > best.tier || (sc.tier == best.tier && sc.sim > best.sim) {
				cp := sc
				best = &cp
			}
		}
		if best != nil {
			out = append(out, *best)
		}
	}
	return out
}

func checkAmbiguity(li Listen, scored []scoredCandidate, tier int) error {
	if tier == 0 {
		// Without artist corroboration, multiple distinct artists matching the
		// exact title are ambiguous.
		artists := map[string]bool{}
		for _, c := range scored {
			artists[c.normArtist] = true
		}
		if len(artists) > 1 {
			return errAmbiguous
		}
		return nil
	}

	// If no exact title match exists, competing fuzzy base titles within 0.03
	// similarity are ambiguous.
	hasExact := slices.ContainsFunc(scored, func(c scoredCandidate) bool { return c.exact })
	if !hasExact {
		byBase := map[string]float64{}
		for _, c := range scored {
			if c.sim > byBase[c.normBase] {
				byBase[c.normBase] = c.sim
			}
		}
		if len(byBase) > 1 {
			sims := make([]float64, 0, len(byBase))
			for _, s := range byBase {
				sims = append(sims, s)
			}
			slices.Sort(sims)
			if sims[len(sims)-1]-sims[len(sims)-2] <= 0.03 {
				return errAmbiguous
			}
		}
	}

	// If the raw title had no feature credit and no guest was corroborated by
	// raw credits, competing distinct featured recordings (without a bare
	// version) are ambiguous.
	_, rawFeats := splitFeatureTitle(cleanPresentationTitle(li.Title))
	if len(rawFeats) == 0 && !slices.ContainsFunc(scored, func(c scoredCandidate) bool { return c.featCorrob }) {
		hasBare := false
		distinctFeats := map[string]bool{}
		for _, c := range scored {
			if c.featKey == "" {
				hasBare = true
			} else {
				distinctFeats[c.featKey] = true
			}
		}
		if !hasBare && len(distinctFeats) > 1 {
			return errAmbiguous
		}
	}
	return nil
}

// Bounded in-memory LRU cache for canonical Last.fm lookups so NowPlaying,
// Played and repeat-one reuse one resolution without extra requests.

type matchKey struct {
	apiKey   string
	library  string
	id       string
	artist   string
	credit   string
	title    string
	album    string
	duration int
}

func newMatchKey(apiKey string, li Listen) matchKey {
	return matchKey{
		apiKey:   apiKey,
		library:  li.Library,
		id:       li.ID,
		artist:   li.Artist,
		credit:   li.Credit,
		title:    li.Title,
		album:    li.Album,
		duration: int(math.Round(li.Duration)),
	}
}

type matchEntry struct {
	artist, title, album string
	err                  error
}

type inflightCall struct {
	done  chan struct{}
	entry matchEntry
	err   error
}

type matchCache struct {
	mu       sync.Mutex
	max      int
	ll       *list.List
	m        map[matchKey]*list.Element
	inflight map[matchKey]*inflightCall
}

type matchCacheNode struct {
	key   matchKey
	entry matchEntry
}

func newMatchCache(max int) *matchCache {
	return &matchCache{
		max:      max,
		ll:       list.New(),
		m:        map[matchKey]*list.Element{},
		inflight: map[matchKey]*inflightCall{},
	}
}

func (c *matchCache) acquire(k matchKey) (*inflightCall, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if existing, ok := c.inflight[k]; ok {
		return existing, false
	}
	call := &inflightCall{done: make(chan struct{})}
	c.inflight[k] = call
	return call, true
}

func (c *matchCache) release(k matchKey, call *inflightCall) {
	c.mu.Lock()
	if c.inflight[k] == call {
		delete(c.inflight, k)
	}
	c.mu.Unlock()
}

func (c *matchCache) get(k matchKey) (matchEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.m[k]
	if !ok {
		return matchEntry{}, false
	}
	c.ll.MoveToFront(el)
	return el.Value.(matchCacheNode).entry, true
}

func (c *matchCache) put(k matchKey, e matchEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.m[k]; ok {
		el.Value = matchCacheNode{key: k, entry: e}
		c.ll.MoveToFront(el)
		return
	}
	c.m[k] = c.ll.PushFront(matchCacheNode{key: k, entry: e})
	for c.ll.Len() > c.max {
		last := c.ll.Back()
		delete(c.m, last.Value.(matchCacheNode).key)
		c.ll.Remove(last)
	}
}
