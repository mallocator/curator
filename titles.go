package main

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
)

// Show names are matched without their year, since Plex, Jellyfin, Sonarr and release names disagree on it. Shows that
// share a name ("One Piece" and "One Piece (2023)") are told apart by the year; if that isn't possible, none matches.

// normalizeTitle makes show names comparable across Plex, Jellyfin and Sonarr: lowercase letters and digits of any
// script, a trailing "(2024)"-style year removed, leading "the" dropped.
func normalizeTitle(s string) string {
	name, _ := splitYear(s)
	return titleLetters(name)
}

// splitYear splits a trailing "(2024)"-style year off a title; 0 if it has none.
func splitYear(s string) (name string, year int) {
	s = strings.TrimSpace(s)
	if i := strings.LastIndex(s, "("); i > 0 && strings.HasSuffix(s, ")") {
		inner := s[i+1 : len(s)-1]
		if len(inner) == 4 && strings.Trim(inner, "0123456789") == "" {
			year, _ = strconv.Atoi(inner)
			return strings.TrimSpace(s[:i]), year
		}
	}
	return s, 0
}

// titleLetters is normalizeTitle without the year handling. A name of symbols only stays as it is, so that it equals
// just itself.
func titleLetters(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range strings.TrimPrefix(s, "the ") {
		if isTitleRune(r) {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return s
	}
	return b.String()
}

// isTitleRune reports whether a character tells names apart: letters, their combining marks and digits. Modifier
// letters such as the ʻ in "Hawaiʻi" are used like an apostrophe.
func isTitleRune(r rune) bool {
	return (unicode.IsLetter(r) || unicode.IsMark(r) || unicode.IsNumber(r)) && (r < 0x02B0 || r > 0x02FF)
}

// sameShow reports whether two show names without their years are the same. Release names leave accents out, and write
// "&" as "and" or leave it out too. An "and" in a name counts: "Love and Death" isn't "Love Death", "Love & Death" is
// either. For shows and films, not accounts: "rené" and "rene" are two people, so normalizeTitle keeps accents.
func sameShow(a, b string) bool {
	x, y := showSpellings(a), showSpellings(b)
	return x[0] == y[0] || x[1] == y[1]
}

// showSpellings returns a show name's titleLetters without accents, first with "&" left out, then with it as "and".
func showSpellings(s string) [2]string {
	s = foldAccents(s)
	return [2]string{titleLetters(s), titleLetters(strings.ReplaceAll(s, "&", " and "))}
}

// accents writes lowercase Latin letters the way release names do.
var accents = strings.NewReplacer(
	"à", "a", "á", "a", "â", "a", "ã", "a", "ä", "a", "å", "a", "ā", "a", "ă", "a", "ą", "a", "æ", "ae",
	"ç", "c", "ć", "c", "ĉ", "c", "ċ", "c", "č", "c", "ď", "d", "đ", "d", "ð", "d",
	"è", "e", "é", "e", "ê", "e", "ë", "e", "ē", "e", "ĕ", "e", "ė", "e", "ę", "e", "ě", "e",
	"ĝ", "g", "ğ", "g", "ġ", "g", "ģ", "g", "ĥ", "h", "ħ", "h",
	"ì", "i", "í", "i", "î", "i", "ï", "i", "ĩ", "i", "ī", "i", "ĭ", "i", "į", "i", "ı", "i",
	"ĵ", "j", "ķ", "k", "ĺ", "l", "ļ", "l", "ľ", "l", "ł", "l", "ñ", "n", "ń", "n", "ņ", "n", "ň", "n",
	"ò", "o", "ó", "o", "ô", "o", "õ", "o", "ö", "o", "ø", "o", "ō", "o", "ŏ", "o", "ő", "o", "œ", "oe",
	"ŕ", "r", "ŗ", "r", "ř", "r", "ś", "s", "ŝ", "s", "ş", "s", "š", "s", "ș", "s", "ß", "ss",
	"ţ", "t", "ť", "t", "ț", "t", "ŧ", "t",
	"ù", "u", "ú", "u", "û", "u", "ü", "u", "ũ", "u", "ū", "u", "ŭ", "u", "ů", "u", "ű", "u", "ų", "u",
	"ŵ", "w", "ý", "y", "ÿ", "y", "ŷ", "y", "ź", "z", "ż", "z", "ž", "z",
)

// foldAccents lowercases s and turns accented Latin letters into plain ones, also those written as a letter and a
// combining accent (file names from a Mac). Marks of other scripts stay: "и" and "й" are different letters.
func foldAccents(s string) string {
	var b strings.Builder
	latin := false
	for _, r := range accents.Replace(strings.ToLower(s)) {
		if latin && r >= 0x0300 && r <= 0x036F {
			continue
		}
		latin = r >= 'a' && r <= 'z'
		b.WriteRune(r)
	}
	return b.String()
}

// sameYear picks among candidates that have the wanted name, given their years (0: not known), and returns their
// indexes: those of the wanted year, else all of them if nothing suggests that they are different shows. With shared
// (another show has this name) only the wanted year counts.
func sameYear(want int, years []int, shared bool) []int {
	var exact, all []int
	alike := true
	for i, y := range years {
		if want != 0 && y == want {
			exact = append(exact, i)
		}
		all = append(all, i)
		alike = alike && y == years[0]
	}
	if len(exact) > 0 || shared {
		return exact
	}
	if alike && len(years) > 0 && (want == 0 || years[0] == 0) {
		return all
	}
	return nil
}

// year is the year in Sonarr's title, else the one the show started; 0 if not known.
func (s *SonarrSeries) year() int {
	if _, y := splitYear(s.Title); y != 0 {
		return y
	}
	return s.Year
}

// seriesNames lists shows with their years, for the log.
func seriesNames(list []*SonarrSeries) string {
	names := make([]string, 0, len(list))
	for _, s := range list {
		name, _ := splitYear(s.Title)
		if y := s.year(); y != 0 {
			name = fmt.Sprintf("%s (%d)", name, y)
		}
		names = append(names, name)
	}
	return strings.Join(names, ", ")
}

// pickSeries finds the show a name from Plex/Jellyfin means among Sonarr's titles and alternate titles. others are
// the further shows with this name; without a match they are all those the name could mean.
func pickSeries(all []SonarrSeries, name string) (match *SonarrSeries, others []*SonarrSeries) {
	base, year := splitYear(name)
	if base == "" {
		return nil, nil
	}
	var same, exact []*SonarrSeries
	var years []int
	for i := range all {
		sr := &all[i]
		titles := []string{sr.Title}
		for _, alt := range sr.AlternateTitles {
			titles = append(titles, alt.Title)
		}
		named, dated := false, false
		for _, t := range titles {
			b, y := splitYear(t)
			if sameShow(b, base) {
				named = true
				dated = dated || (year != 0 && y == year)
			}
		}
		if named {
			same, years = append(same, sr), append(years, sr.year())
		}
		if dated {
			exact = append(exact, sr)
		}
	}
	if len(exact) == 0 { // no title carries the year
		for _, i := range sameYear(year, years, false) {
			exact = append(exact, same[i])
		}
	}
	if len(exact) != 1 {
		return nil, same
	}
	for _, sr := range same {
		if sr != exact[0] {
			others = append(others, sr)
		}
	}
	return exact[0], others
}
