package parse

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"

	"golang.org/x/net/html"
)

const (
	maxOutputBytes = 1 << 20
	scheduleMarker = "DisconSchedule"
	factMarker     = scheduleMarker + ".fact"
	emergencyWord  = "екстрен"
	attentionClass = "m-attention__text"
	updateLayout   = "02.01.2006 15:04"

	botCheckMarker = "/_Incapsula_Resource"
	// maxBotCheckBytes is far above the pages of the bot check, which have less than 1 KiB, and far below DTEK's, which
	// have about 1 MiB. Imperva can put its script into the pages of a site too, so the marker alone proves nothing.
	maxBotCheckBytes = 4 << 10
)

var (
	kyivLoc = mustLoadKyiv()

	expectedGroups = []string{
		"GPV1.1", "GPV1.2",
		"GPV2.1", "GPV2.2",
		"GPV3.1", "GPV3.2",
		"GPV4.1", "GPV4.2",
		"GPV5.1", "GPV5.2",
		"GPV6.1", "GPV6.2",
	}

	allowedValues = map[string]struct{}{
		"yes":     {},
		"no":      {},
		"first":   {},
		"second":  {},
		"maybe":   {},
		"mfirst":  {},
		"msecond": {},
	}
)

func mustLoadKyiv() *time.Location {
	loc, err := time.LoadLocation("Europe/Kyiv")
	if err != nil {
		panic(fmt.Sprintf("load Europe/Kyiv timezone: %v", err))
	}
	return loc
}

// ErrBotCheck means that the site answered with the page of Imperva's bot check in place of its own.
var ErrBotCheck = errors.New("refused by the bot check")

// Result is the validated JSON document ready to write for outages-server.
type Result struct {
	JSON             []byte
	AttentionMissing bool
	FactUpdate       string // empty if the page has no schedule
	DayCount         int
	// Content is what the page says, without the time of the reading, to compare two readings of the page.
	// It is empty for the pages of DTEK, which are not compared.
	Content string
}

type outputDocument struct {
	ReadAt    string          `json:"readAt"`
	Fact      json.RawMessage `json:"fact"`
	Attention outputAttention `json:"attention"`
}

type outputAttention struct {
	Text *string `json:"text"`
}

// ParsePage extracts DisconSchedule.fact and .m-attention__text from raw HTML,
// validates all rules enforced by outages-server's DtekFileParser/DtekSource,
// and returns the encoded JSON file bytes. A page without any schedule whose banner
// tells of emergency shutdowns gives a file with a null fact.
func ParsePage(htmlDoc string, readAt time.Time) (Result, error) {
	if strings.TrimSpace(htmlDoc) == "" {
		return Result{}, errors.New("empty page")
	}

	rawFact, factErr := extractFactObject(htmlDoc)
	if factErr != nil && IsBotCheck(htmlDoc) {
		return Result{}, ErrBotCheck
	}

	attentionText, attentionMissing, err := extractAttention(htmlDoc)
	if err != nil {
		return Result{}, err
	}

	var factUpdate string
	var dayCount int
	if factErr == nil {
		factUpdate, dayCount, err = validateFact(rawFact, readAt)
		if err != nil {
			return Result{}, err
		}
	} else if !isEmergencyPage(htmlDoc, attentionText) {
		return Result{}, factErr
	}

	doc := outputDocument{
		ReadAt:    readAt.UTC().Format(time.RFC3339),
		Fact:      json.RawMessage(rawFact),
		Attention: outputAttention{Text: attentionText},
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(doc); err != nil {
		return Result{}, fmt.Errorf("encode output json: %w", err)
	}
	encoded := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	if len(encoded) > maxOutputBytes {
		return Result{}, fmt.Errorf("output json size %d exceeds %d byte limit", len(encoded), maxOutputBytes)
	}

	return Result{
		JSON:             encoded,
		AttentionMissing: attentionMissing,
		FactUpdate:       factUpdate,
		DayCount:         dayCount,
	}, nil
}

// IsBotCheck reports whether page is one of Imperva's bot check: the script that tests a browser, or a refusal.
func IsBotCheck(page string) bool {
	return len(page) <= maxBotCheckBytes && strings.Contains(page, botCheckMarker)
}

// isEmergencyPage reports whether htmlDoc is the page that DTEK shows in place of the schedule during emergency shutdowns.
// A page that mentions the schedule object in a form not known here is a changed one, whatever its banner says.
func isEmergencyPage(htmlDoc string, attentionText *string) bool {
	return attentionText != nil && !strings.Contains(htmlDoc, scheduleMarker) &&
		strings.Contains(strings.ToLower(*attentionText), emergencyWord)
}

// HasFactObject reports whether htmlDoc contains a complete DisconSchedule.fact = {...} object literal.
func HasFactObject(htmlDoc string) bool {
	_, err := extractFactObject(htmlDoc)
	return err == nil
}

// extractFactObject locates `DisconSchedule.fact = {...}` and finds the matching
// closing brace by counting braces outside string literals.
func extractFactObject(s string) ([]byte, error) {
	searchFrom := 0
	for {
		idx := strings.Index(s[searchFrom:], factMarker)
		if idx < 0 {
			return nil, errors.New("DisconSchedule.fact assignment not found")
		}
		pos := searchFrom + idx + len(factMarker)
		pos = skipASCIIWhitespace(s, pos)
		if pos >= len(s) || s[pos] != '=' {
			searchFrom = searchFrom + idx + len(factMarker)
			continue
		}
		pos = skipASCIIWhitespace(s, pos+1)
		if pos >= len(s) || s[pos] != '{' {
			searchFrom = pos
			continue
		}
		end, err := findMatchingBrace(s, pos)
		if err != nil {
			return nil, err
		}
		return []byte(s[pos : end+1]), nil
	}
}

func skipASCIIWhitespace(s string, i int) int {
	for i < len(s) {
		switch s[i] {
		case ' ', '\t', '\r', '\n':
			i++
		default:
			return i
		}
	}
	return i
}

func findMatchingBrace(s string, openIdx int) (int, error) {
	depth := 0
	var quote byte
	escaped := false

	for i := openIdx; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}

		switch c {
		case '"', '\'', '`':
			quote = c
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i, nil
			}
		}
	}
	return -1, errors.New("unterminated DisconSchedule.fact object")
}

type rawFactStruct struct {
	Update *string         `json:"update"`
	Today  json.RawMessage `json:"today"`
	Data   json.RawMessage `json:"data"`
}

func validateFact(raw []byte, readAt time.Time) (string, int, error) {
	var fact rawFactStruct
	if err := json.Unmarshal(raw, &fact); err != nil {
		return "", 0, fmt.Errorf("invalid fact json: %w", err)
	}
	if fact.Update == nil {
		return "", 0, errors.New("fact.update is missing")
	}
	parsedUpdate, err := time.ParseInLocation(updateLayout, *fact.Update, kyivLoc)
	if err != nil || parsedUpdate.Format(updateLayout) != *fact.Update {
		return "", 0, fmt.Errorf("fact.update is not a valid date and time: %q", *fact.Update)
	}

	todayRaw := strings.TrimSpace(string(fact.Today))
	if todayRaw == "" {
		return "", 0, errors.New("fact.today is missing")
	}
	todayDate, err := parseKyivMidnight(todayRaw)
	if err != nil {
		return "", 0, fmt.Errorf("fact.today: %w", err)
	}
	readAtKyiv := readAt.In(kyivLoc)
	if todayDate.Year() != readAtKyiv.Year() || todayDate.Month() != readAtKyiv.Month() || todayDate.Day() != readAtKyiv.Day() {
		return "", 0, fmt.Errorf("fact.today (%s) does not match readAt Kyiv date (%s)",
			todayDate.Format("2006-01-02"), readAtKyiv.Format("2006-01-02"))
	}

	dataTrimmed := bytes.TrimSpace(fact.Data)
	if len(dataTrimmed) == 0 || bytes.Equal(dataTrimmed, []byte("null")) {
		return "", 0, errors.New("fact.data is missing or null")
	}

	switch dataTrimmed[0] {
	case '[':
		var arr []json.RawMessage
		if err := json.Unmarshal(dataTrimmed, &arr); err != nil {
			return "", 0, fmt.Errorf("fact.data array: %w", err)
		}
		if len(arr) != 0 {
			return "", 0, fmt.Errorf("fact.data array must be empty, got %d items", len(arr))
		}
		return *fact.Update, 0, nil

	case '{':
		var days map[string]json.RawMessage
		if err := json.Unmarshal(dataTrimmed, &days); err != nil {
			return "", 0, fmt.Errorf("fact.data object: %w", err)
		}
		for dayKey, dayVal := range days {
			dayDate, err := parseKyivMidnight(dayKey)
			if err != nil {
				return "", 0, fmt.Errorf("fact.data key %q: %w", dayKey, err)
			}
			if err := validateDay(dayDate.Format("2006-01-02"), dayVal); err != nil {
				return "", 0, err
			}
		}
		return *fact.Update, len(days), nil

	default:
		return "", 0, errors.New("fact.data must be an object or empty array")
	}
}

// Day returns the day of t in Kyiv, such as 2026-12-26.
func Day(t time.Time) string {
	return t.In(kyivLoc).Format(time.DateOnly)
}

// SameDay reports whether a and b are on the same day in Kyiv.
func SameDay(a, b time.Time) bool {
	return Day(a) == Day(b)
}

func parseKyivMidnight(secStr string) (time.Time, error) {
	sec, err := strconv.ParseInt(secStr, 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("not a unix timestamp in seconds: %q", secStr)
	}
	// Guard against extreme epoch values that overflow year ranges in downstream parsers.
	if sec < 946684800 || sec > 4102444800 {
		return time.Time{}, fmt.Errorf("timestamp out of valid range: %q", secStr)
	}
	t := time.Unix(sec, 0).In(kyivLoc)
	if t.Hour() != 0 || t.Minute() != 0 || t.Second() != 0 {
		return time.Time{}, fmt.Errorf("not midnight in Europe/Kyiv: %q (%s)", secStr, t.Format(time.RFC3339))
	}
	return t, nil
}

func validateDay(dayLabel string, raw json.RawMessage) error {
	var groups map[string]map[string]string
	if err := json.Unmarshal(raw, &groups); err != nil {
		return fmt.Errorf("%s: invalid day schedule: %w", dayLabel, err)
	}
	if len(groups) != len(expectedGroups) {
		return fmt.Errorf("%s: expected %d groups, got %d", dayLabel, len(expectedGroups), len(groups))
	}
	for _, group := range expectedGroups {
		hours, ok := groups[group]
		if !ok {
			return fmt.Errorf("%s: missing group %s", dayLabel, group)
		}
		if len(hours) != 24 {
			return fmt.Errorf("%s, %s: expected 24 hours, got %d", dayLabel, group, len(hours))
		}
		for h := 1; h <= 24; h++ {
			key := strconv.Itoa(h)
			val, ok := hours[key]
			if !ok {
				return fmt.Errorf("%s, %s: missing hour %s", dayLabel, group, key)
			}
			if _, ok := allowedValues[val]; !ok {
				return fmt.Errorf("%s, %s, hour %s: unknown value %q", dayLabel, group, key, val)
			}
		}
	}
	return nil
}

func extractAttention(htmlDoc string) (*string, bool, error) {
	root, err := html.Parse(strings.NewReader(htmlDoc))
	if err != nil {
		return nil, false, fmt.Errorf("parse html: %w", err)
	}
	nodes := findByClass(root, attentionClass)
	if len(nodes) == 0 {
		return nil, true, nil
	}

	var b strings.Builder
	for _, node := range nodes {
		ensureNewline(&b)
		collectText(node, &b)
	}

	normalized := strings.ReplaceAll(b.String(), "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	lines := strings.Split(normalized, "\n")
	cleaned := make([]string, 0, len(lines))
	for _, line := range lines {
		trimmed := strings.Trim(line, " \t")
		if trimmed == "" && len(cleaned) == 0 {
			continue
		}
		cleaned = append(cleaned, trimmed)
	}
	for len(cleaned) > 0 && cleaned[len(cleaned)-1] == "" {
		cleaned = cleaned[:len(cleaned)-1]
	}
	if len(cleaned) == 0 {
		return nil, false, nil
	}
	text := strings.Join(cleaned, "\n")
	return &text, false, nil
}

// findByClass returns the elements with the class target in document order, without those inside another one.
func findByClass(n *html.Node, target string) []*html.Node {
	if n.Type == html.ElementNode {
		for _, a := range n.Attr {
			if a.Key == "class" {
				for _, tok := range strings.Fields(a.Val) {
					if tok == target {
						return []*html.Node{n}
					}
				}
			}
		}
	}
	var found []*html.Node
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		found = append(found, findByClass(c, target)...)
	}
	return found
}

func collectText(n *html.Node, b *strings.Builder) {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		switch c.Type {
		case html.TextNode:
			b.WriteString(c.Data)
		case html.ElementNode:
			switch c.Data {
			case "script", "style":
				continue
			case "br":
				b.WriteByte('\n')
			case "p", "div", "li", "tr":
				ensureNewline(b)
				collectText(c, b)
				ensureNewline(b)
			default:
				collectText(c, b)
			}
		}
	}
}

func ensureNewline(b *strings.Builder) {
	s := b.String()
	if len(s) > 0 && s[len(s)-1] != '\n' {
		b.WriteByte('\n')
	}
}
