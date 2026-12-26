package ztoe

import (
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"golang.org/x/text/encoding/charmap"
)

type file struct {
	ReadAt    string                         `json:"readAt"`
	Days      map[string]map[string][]string `json:"days"`
	Emergency bool                           `json:"emergency"`
}

// saved returns a page as the site sent it, in windows-1251.
func saved(t *testing.T, name string) string {
	t.Helper()
	f, err := os.Open("testdata/" + name + ".html.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	r, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	page, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(page)
}

func at(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func parsed(t *testing.T, page, readAt string) file {
	t.Helper()
	res, err := Parse(page, at(t, readAt))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	var f file
	if err := json.Unmarshal(res.JSON, &f); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if res.DayCount != len(f.Days) {
		t.Fatalf("DayCount=%d for %d days", res.DayCount, len(f.Days))
	}
	return f
}

// day renders the table of a day with the site's markup, with the given half-hours off.
func day(date string, off map[string][]int) string {
	var b strings.Builder
	fmt.Fprintf(&b, `<table><tr><td rowspan="2">Черга</td><td rowspan="2">Підчерга</td><td>&nbsp;</td><td colspan="48"><b>%s</b></td></tr><tr><td>&nbsp;</td>`, date)
	for i := range 48 {
		fmt.Fprintf(&b, `<td style="background: white;">%s-%s</td>`, clock(i), clock(i+1))
	}
	b.WriteString(`</tr>`)
	for g := range 12 {
		group := fmt.Sprintf("%d.%d", g/2+1, g%2+1)
		b.WriteString(`<tr>`)
		if g%2 == 0 {
			fmt.Fprintf(&b, `<td style="background: white;" rowspan="2"><b>%d</b></td>`, g/2+1)
		}
		fmt.Fprintf(&b, `<td style="background: white;"><a href="/unhooking-search.php?pidcherga_id=%d"><b>%s</b></a></td><td>&nbsp;</td>`, g+1, group)
		colors := make([]string, 48)
		for i := range colors {
			colors[i] = "#ffffff"
		}
		for _, i := range off[group] {
			colors[i] = "#ff3333"
		}
		for _, c := range colors {
			fmt.Fprintf(&b, `<td style="border: 1pt; background: %s;"><a href="/unhooking-search.php?pidcherga_id=%d">&nbsp;</a></td>`, c, g+1)
		}
		b.WriteString(`</tr>`)
	}
	b.WriteString(`</table>`)
	return b.String()
}

func page(days ...string) string {
	return `<html><body><table><tr><td><h3>УВАГА!</h3><h4>Дата оновлення інформації - 17:00 26.12.2026</h4>` +
		strings.Join(days, "") + `</td></tr></table></body></html>`
}

func clock(slot int) string { return fmt.Sprintf("%02d:%02d", slot/2, slot%2*30) }

const evening = "2026-12-26T15:14:15Z"

func TestParse_SavedPageWithTomorrow(t *testing.T) {
	f := parsed(t, saved(t, "2026-12-03"), "2026-12-03T19:58:00Z")

	if f.ReadAt != "2026-12-03T19:58:00Z" || f.Emergency {
		t.Fatalf("readAt=%q emergency=%v", f.ReadAt, f.Emergency)
	}
	if !reflect.DeepEqual(f.Days, savedDays) {
		t.Fatalf("got %v", f.Days)
	}
}

func TestParse_SavedPageDuringEmergencyShutdowns(t *testing.T) {
	f := parsed(t, saved(t, "2026-10-23-emergency"), "2026-10-23T08:14:34Z")

	if !f.Emergency || len(f.Days) != 0 || f.Days == nil {
		t.Fatalf("got %+v", f)
	}
}

func TestParse_SchedulesNotInForceWithoutEmergency(t *testing.T) {
	f := parsed(t, `<h3>Графіки погодинних відключень<br>електроенергії наразі не діють.</h3>`, evening)

	if f.Emergency || len(f.Days) != 0 || f.Days == nil {
		t.Fatalf("got %+v", f)
	}
}

func TestParse_GroupWithoutOutagesHasAnEmptyList(t *testing.T) {
	f := parsed(t, page(day("26.12.2026", map[string][]int{"4.1": {0, 35, 36, 47}})), evening)

	want := []string{"00:00-00:30", "17:30-18:30", "23:30-24:00"}
	if got := f.Days["2026-12-26"]["4.1"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("4.1: %v", got)
	}
	if got := f.Days["2026-12-26"]["4.2"]; got == nil || len(got) != 0 {
		t.Fatalf("4.2: %v", got)
	}
}

func TestParse_LeavesOutDaysThatAreOver(t *testing.T) {
	f := parsed(t, page(day("26.12.2026", nil), day("27.12.2026", nil)), "2026-12-26T22:01:00Z")

	if _, ok := f.Days["2026-12-27"]; !ok || len(f.Days) != 1 {
		t.Fatalf("got %v", f.Days)
	}
}

// The text of a browser is in UTF-8, that of a plain request in windows-1251.
func TestParse_ContentDependsOnlyOnWhatThePageSays(t *testing.T) {
	utf8Page := page(day("26.12.2026", map[string][]int{"4.1": {35}}))
	cp1251Page, err := charmap.Windows1251.NewEncoder().String(utf8Page)
	if err != nil {
		t.Fatal(err)
	}
	content := func(page, readAt string) string {
		res, err := Parse(page, at(t, readAt))
		if err != nil {
			t.Fatal(err)
		}
		return res.Content
	}

	first := content(utf8Page, evening)
	if first == "" {
		t.Fatal("no content")
	}
	if got := content(strings.Replace(cp1251Page, "17:00", "17:30", 1), "2026-12-26T15:44:15Z"); got != first {
		t.Fatalf("got %s, want %s", got, first)
	}
	if got := content(page(day("26.12.2026", nil)), evening); got == first {
		t.Fatal("same content for other hours")
	}
}

func TestParse_Rejects(t *testing.T) {
	good := day("26.12.2026", nil)
	for name, tc := range map[string]struct{ page, reason string }{
		"empty page":           {"", "no schedule"},
		"other page":           {"<html><body>Технічні роботи</body></html>", "no schedule"},
		"only another day":     {page(day("25.12.2026", nil)), "no table for 2026-12-26"},
		"only tomorrow":        {page(day("27.12.2026", nil)), "no table for 2026-12-26"},
		"the same day twice":   {page(good, good), "2026-12-26: two tables"},
		"impossible date":      {page(day("31.02.2026", nil)), "not a date"},
		"unknown colour":       {page(strings.Replace(good, "#ffffff", "#ffff00", 1)), "2026-12-26, group 1.1: unknown colour"},
		"missing half-hour":    {page(strings.Replace(good, `background: #ffffff`, ``, 1)), "2026-12-26, group 1.1: 47 half-hours"},
		"missing group":        {page(strings.Replace(good, `<b>4.2</b>`, ``, 1)), "2026-12-26: no group 4.2"},
		"group twice":          {page(strings.Replace(good, `<b>4.2</b>`, `<b>4.1</b>`, 1)), "2026-12-26: two rows for group 4.1"},
		"unknown group":        {page(strings.Replace(good, `<b>4.2</b>`, `<b>7.1</b>`, 1)), "2026-12-26: unknown group 7.1"},
		"other half-hours":     {page(strings.Replace(good, "00:00-00:30", "01:00-01:30", 1)), "2026-12-26: unexpected half-hours"},
		"no line of the hours": {page(strings.ReplaceAll(good, ":30", ".30")), "2026-12-26: unexpected half-hours"},
	} {
		t.Run(name, func(t *testing.T) {
			res, err := Parse(tc.page, at(t, evening))
			if err == nil {
				t.Fatalf("accepted: %s", res.JSON)
			}
			if !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("got %q, want %q", err, tc.reason)
			}
		})
	}
}
