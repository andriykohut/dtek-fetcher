// Package ztoe reads the shutdown schedules of Zhytomyroblenergo.
//
// The site gives some programs a page with other hours, which looks as valid as the real one. So a page alone does not
// show whether its hours are right, and two different clients have to get the same Content.
package ztoe

import (
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/andriykohut/outages-fetcher/internal/parse"
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
	"golang.org/x/text/encoding/charmap"
)

const halfHours = 48

var (
	groups = []string{"1.1", "1.2", "2.1", "2.2", "3.1", "3.2", "4.1", "4.2", "5.1", "5.2", "6.1", "6.2"}

	// colors tells for the colour of a cell whether the power is off.
	colors = map[string]bool{"#ffffff": false, "#ff3333": true}

	hoursLine = func() string {
		cells := make([]string, halfHours)
		for i := range cells {
			cells[i] = span(i, i+1)
		}
		return strings.Join(cells, " ")
	}()

	date       = regexp.MustCompile(`^\d{2}\.\d{2}\.\d{4}$`)
	group      = regexp.MustCompile(`^\d+\.\d+$`)
	background = regexp.MustCompile(`background:\s*(#[0-9a-fA-F]+)`)
	notInForce = regexp.MustCompile(`(?i)графіки погодинних відключень[^.]{0,80} не діють`)
	emergency  = regexp.MustCompile(`(?i)аварійн\p{L}* (?:знеструмлен|відключен)`)
)

type document struct {
	ReadAt    string                         `json:"readAt,omitempty"`
	Days      map[string]map[string][]string `json:"days"`
	Emergency bool                           `json:"emergency"`
}

// Parse makes the file for outages-server from the page as it was at readAt. A page in windows-1251 is decoded first.
//
// The file has the outages of every group for today and each later day on the page. When the page says that the schedules
// are not in force, it has no days, and tells whether emergency shutdowns are the reason. Any other page without a table
// for today, or with one in an unknown form, is an error.
//
// The page's «Дата оновлення» is left out: it is always the last half-hour, also when the hours have changed since.
func Parse(page string, readAt time.Time) (parse.Result, error) {
	if !utf8.ValidString(page) {
		decoded, err := charmap.Windows1251.NewDecoder().String(page)
		if err != nil {
			return parse.Result{}, fmt.Errorf("decode windows-1251: %w", err)
		}
		page = decoded
	}
	root, err := html.Parse(strings.NewReader(page))
	if err != nil {
		return parse.Result{}, fmt.Errorf("parse html: %w", err)
	}
	doc := document{}
	if doc.Days, err = tables(root); err != nil {
		return parse.Result{}, err
	}
	today := parse.Day(readAt)
	if len(doc.Days) == 0 {
		said := text(root)
		if !notInForce.MatchString(said) {
			return parse.Result{}, errors.New("no schedule and no word that schedules are not in force")
		}
		doc.Emergency = emergency.MatchString(said)
	} else if doc.Days[today] == nil {
		return parse.Result{}, fmt.Errorf("no table for %s", today)
	}
	for day := range doc.Days {
		if day < today {
			delete(doc.Days, day)
		}
	}

	content, err := json.Marshal(doc)
	if err != nil {
		return parse.Result{}, fmt.Errorf("encode json: %w", err)
	}
	doc.ReadAt = readAt.UTC().Format(time.RFC3339)
	file, err := json.Marshal(doc)
	if err != nil {
		return parse.Result{}, fmt.Errorf("encode json: %w", err)
	}
	return parse.Result{JSON: file, DayCount: len(doc.Days), Content: string(content)}, nil
}

// tables returns the outages of each group for each day on the page. It is empty, not nil, for a page without tables.
func tables(root *html.Node) (map[string]map[string][]string, error) {
	days := map[string]map[string][]string{}
	withHours := map[string]bool{}
	day := ""
	for row := range root.Descendants() {
		if row.DataAtom != atom.Tr || contains(row, atom.Tr) {
			continue
		}
		if written := heading(row); written != "" {
			d, err := time.Parse("02.01.2006", written)
			if err != nil {
				return nil, fmt.Errorf("not a date: %s", written)
			}
			day = d.Format(time.DateOnly)
			if days[day] != nil {
				return nil, fmt.Errorf("%s: two tables", day)
			}
			days[day] = map[string][]string{}
			continue
		}
		if day == "" {
			continue
		}
		if text(row) == hoursLine {
			withHours[day] = true
			continue
		}
		name := label(row)
		if name == "" {
			continue
		}
		if !slices.Contains(groups, name) {
			return nil, fmt.Errorf("%s: unknown group %s", day, name)
		}
		if days[day][name] != nil {
			return nil, fmt.Errorf("%s: two rows for group %s", day, name)
		}
		outages, err := outages(row)
		if err != nil {
			return nil, fmt.Errorf("%s, group %s: %w", day, name, err)
		}
		days[day][name] = outages
	}
	for day, rows := range days {
		if !withHours[day] {
			return nil, fmt.Errorf("%s: unexpected half-hours", day)
		}
		for _, name := range groups {
			if rows[name] == nil {
				return nil, fmt.Errorf("%s: no group %s", day, name)
			}
		}
	}
	return days, nil
}

// heading returns the date above the 48 half-hours of a table, or "" for any other row.
func heading(row *html.Node) string {
	for cell := range cells(row) {
		if attr(cell, "colspan") == fmt.Sprint(halfHours) && date.MatchString(text(cell)) {
			return text(cell)
		}
	}
	return ""
}

// label returns the group that a row names with the link to its addresses, or "" for any other row.
func label(row *html.Node) string {
	for cell := range cells(row) {
		for n := range cell.Descendants() {
			if n.DataAtom == atom.A && strings.Contains(attr(n, "href"), "pidcherga_id=") && group.MatchString(text(n)) {
				return text(n)
			}
		}
	}
	return ""
}

// outages returns the hours without power in the row of a group, such as "17:30-20:00". It is empty, not nil, without any.
func outages(row *html.Node) ([]string, error) {
	var off []bool
	for cell := range cells(row) {
		m := background.FindStringSubmatch(attr(cell, "style"))
		if m == nil {
			continue
		}
		isOff, ok := colors[strings.ToLower(m[1])]
		if !ok {
			return nil, fmt.Errorf("unknown colour %s", m[1])
		}
		off = append(off, isOff)
	}
	if len(off) != halfHours {
		return nil, fmt.Errorf("%d half-hours", len(off))
	}
	spans := []string{}
	for from := 0; from < halfHours; from++ {
		if !off[from] {
			continue
		}
		to := from
		for to < halfHours && off[to] {
			to++
		}
		spans = append(spans, span(from, to))
		from = to
	}
	return spans, nil
}

// span returns the time from one half-hour of the day to another, each from 0 to 48.
func span(from, to int) string {
	return fmt.Sprintf("%02d:%02d-%02d:%02d", from/2, from%2*30, to/2, to%2*30)
}

func cells(row *html.Node) iter.Seq[*html.Node] {
	return func(yield func(*html.Node) bool) {
		for n := range row.ChildNodes() {
			if n.DataAtom == atom.Td && !yield(n) {
				return
			}
		}
	}
}

func contains(n *html.Node, tag atom.Atom) bool {
	for d := range n.Descendants() {
		if d.DataAtom == tag {
			return true
		}
	}
	return false
}

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

// text returns the text in n with single spaces.
func text(n *html.Node) string {
	var b strings.Builder
	for d := range n.Descendants() {
		if d.Type == html.TextNode {
			b.WriteString(d.Data)
			b.WriteByte(' ')
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}
