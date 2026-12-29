package parse

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

const (
	todayKey    = "1798236000" // 2026-12-26 00:00:00 Europe/Kyiv
	tomorrowKey = "1798322400" // 2026-12-27 00:00:00 Europe/Kyiv
)

var (
	validReadAt = time.Date(2026, 12, 26, 7, 20, 3, 0, time.UTC)
	allGroups   = []string{
		"GPV1.1", "GPV1.2", "GPV2.1", "GPV2.2", "GPV3.1", "GPV3.2",
		"GPV4.1", "GPV4.2", "GPV5.1", "GPV5.2", "GPV6.1", "GPV6.2",
	}
)

func makeHours(overrides map[int]string) string {
	parts := make([]string, 0, 24)
	for h := 1; h <= 24; h++ {
		v := "yes"
		if ov, ok := overrides[h]; ok {
			v = ov
		}
		parts = append(parts, fmt.Sprintf(`"%d":"%s"`, h, v))
	}
	return "{" + strings.Join(parts, ",") + "}"
}

func makeDay(overrides map[string]string) string {
	parts := make([]string, 0, len(allGroups))
	for _, g := range allGroups {
		h := makeHours(nil)
		if ov, ok := overrides[g]; ok {
			h = ov
		}
		parts = append(parts, fmt.Sprintf(`"%s":%s`, g, h))
	}
	return "{" + strings.Join(parts, ",") + "}"
}

func makeHTML(factJSON string, attentionHTML string) string {
	return fmt.Sprintf(`<!doctype html>
<html lang="uk">
<head><title>Графік відключень</title></head>
<body>
%s
<script>
var DisconSchedule = {};
DisconSchedule.preset = {"foo": "bar"};
DisconSchedule.fact = %s;
DisconSchedule.other = { "ignored": true };
</script>
</body>
</html>`, attentionHTML, factJSON)
}

func TestParsePage_ValidSingleDayAndBannerWithBR(t *testing.T) {
	day := makeDay(map[string]string{
		"GPV2.1": makeHours(map[int]string{18: "no", 19: "first", 20: "second", 21: "maybe", 22: "mfirst", 23: "msecond"}),
	})
	fact := fmt.Sprintf(`{"update":"26.12.2026 07:38","today":%s,"data":{"%s":%s}}`, todayKey, todayKey, day)
	banner := `<div class="m-attention"><div class="m-attention__text">За наказом НЕК Укренерго введені екстрені відключення електроенергії.<br>Графіки відключень при цьому не діють.</div></div>`

	res, err := ParsePage(makeHTML(fact, banner), validReadAt)
	if err != nil {
		t.Fatalf("expected success, got error: %v", err)
	}
	if res.AttentionMissing {
		t.Fatalf("expected AttentionMissing=false")
	}
	if res.FactUpdate != "26.12.2026 07:38" {
		t.Fatalf("unexpected FactUpdate: %q", res.FactUpdate)
	}
	if res.DayCount != 1 {
		t.Fatalf("expected DayCount=1, got %d", res.DayCount)
	}

	var out struct {
		ReadAt    string          `json:"readAt"`
		Fact      json.RawMessage `json:"fact"`
		Attention struct {
			Text *string `json:"text"`
		} `json:"attention"`
	}
	if err := json.Unmarshal(res.JSON, &out); err != nil {
		t.Fatalf("output is not valid JSON: %v", err)
	}
	if out.ReadAt != "2026-12-26T07:20:03Z" {
		t.Fatalf("unexpected readAt: %q", out.ReadAt)
	}
	if string(out.Fact) != fact {
		t.Fatalf("fact was modified:\ngot:  %s\nwant: %s", string(out.Fact), fact)
	}
	wantBanner := "За наказом НЕК Укренерго введені екстрені відключення електроенергії.\nГрафіки відключень при цьому не діють."
	if out.Attention.Text == nil || *out.Attention.Text != wantBanner {
		t.Fatalf("unexpected attention.text: got %v, want %q", out.Attention.Text, wantBanner)
	}
}

func TestParsePage_TodayAndTomorrow(t *testing.T) {
	fact := fmt.Sprintf(`{"update":"26.12.2026 09:00","today":%s,"data":{"%s":%s,"%s":%s}}`,
		todayKey, todayKey, makeDay(nil), tomorrowKey, makeDay(nil))
	banner := `<div class="notice m-attention__text extra">Ми проводимо технічні роботи &amp; оновлення</div>`

	res, err := ParsePage(makeHTML(fact, banner), validReadAt)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.DayCount != 2 {
		t.Fatalf("expected DayCount=2, got %d", res.DayCount)
	}
	if !strings.Contains(string(res.JSON), `"Ми проводимо технічні роботи \u0026 оновлення"`) &&
		!strings.Contains(string(res.JSON), `"Ми проводимо технічні роботи & оновлення"`) {
		t.Fatalf("expected decoded ampersand in banner, got: %s", string(res.JSON))
	}
}

func TestParsePage_EmptyDataArray(t *testing.T) {
	fact := fmt.Sprintf(`{"update":"26.12.2026 00:01","today":%s,"data":[]}`, todayKey)
	banner := `<div class="m-attention__text">Очікуємо графік</div>`

	res, err := ParsePage(makeHTML(fact, banner), validReadAt)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.DayCount != 0 {
		t.Fatalf("expected DayCount=0, got %d", res.DayCount)
	}
}

func TestParsePage_MissingBannerSetsNullAndFlagsWarning(t *testing.T) {
	fact := fmt.Sprintf(`{"update":"26.12.2026 07:38","today":%s,"data":[]}`, todayKey)

	res, err := ParsePage(makeHTML(fact, ""), validReadAt)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !res.AttentionMissing {
		t.Fatalf("expected AttentionMissing=true when .m-attention__text is absent")
	}
	if !strings.Contains(string(res.JSON), `"attention":{"text":null}`) {
		t.Fatalf("expected explicit attention.text=null, got: %s", string(res.JSON))
	}
}

func TestParsePage_KeepsEveryBanner(t *testing.T) {
	fact := fmt.Sprintf(`{"update":"26.12.2026 07:38","today":%s,"data":[]}`, todayKey)
	banners := `<div class="m-attention__text">Технічні роботи.</div><p>Інше</p>` +
		`<div class="m-attention__text"></div>` +
		`<div class="m-attention__text">Введені <span class="m-attention__text">екстрені</span> відключення.</div>`

	res, err := ParsePage(makeHTML(fact, banners), validReadAt)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(string(res.JSON), `"attention":{"text":"Технічні роботи.\nВведені екстрені відключення."}`) {
		t.Fatalf("expected both banners once each, got: %s", string(res.JSON))
	}
}

// emergencyBanner is the pop-up of dtek-krem.com.ua on 2026-12-29, when the page had no schedule.
const emergencyBanner = `<div class="modal__container m-attention__container"><div class="m-attention__body"><div class="m-attention__text">` +
	`<p>За наказом НЕК Укренерго введені<strong> екстрені відключення</strong> <strong>електроенергії</strong>.<br>` +
	`Графіки відключень при цьому не діють.  Будь ласка, розумно споживайте електроенергію, щоб допомогти стабілізувати енергосистему.&nbsp;</p>` +
	"\n<p>&nbsp;</p></div></div></div>"

func TestParsePage_EmergencyPageHasNoSchedule(t *testing.T) {
	res, err := ParsePage("<html><body>"+emergencyBanner+"</body></html>", validReadAt)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := `{"readAt":"2026-12-26T07:20:03Z","fact":null,"attention":{"text":"` +
		`За наказом НЕК Укренерго введені екстрені відключення електроенергії.\n` +
		`Графіки відключень при цьому не діють.  Будь ласка, розумно споживайте електроенергію, щоб допомогти стабілізувати енергосистему.` +
		"\u00a0\\n\\n\u00a0" + `"}}`
	if string(res.JSON) != want {
		t.Fatalf("got:  %s\nwant: %s", res.JSON, want)
	}
	if res.FactUpdate != "" || res.DayCount != 0 {
		t.Fatalf("unexpected FactUpdate %q and DayCount %d", res.FactUpdate, res.DayCount)
	}
}

func TestParsePage_BracesInsideStringsInFact(t *testing.T) {
	// Extra string field containing braces and escaped quotes must not break brace counting.
	fact := fmt.Sprintf(`{"note":"a } { \" } string","update":"26.12.2026 07:38","today":%s,"data":[]}`, todayKey)
	res, err := ParsePage(makeHTML(fact, `<div class="m-attention__text">ok</div>`), validReadAt)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(string(res.JSON), `a } { \" } string`) {
		t.Fatalf("fact string with braces was mangled: %s", string(res.JSON))
	}
}

func TestParsePage_TellsTheBotCheckFromAChangedPage(t *testing.T) {
	const checkScript = `<script src="/_Incapsula_Resource?SWJIYLWA=1"></script>`
	cases := []struct {
		name     string
		html     string
		botCheck bool
	}{
		{
			name:     "script check",
			html:     `<html><head><meta name="robots" content="noindex,nofollow">` + checkScript + `</head><body></body></html>`,
			botCheck: true,
		},
		{
			name: "refusal",
			html: `<html style="height:100%"><head><meta name="ROBOTS" content="NOINDEX, NOFOLLOW">` + checkScript + `</head><body style="margin:0px;height:100%">` +
				`<iframe id="main-iframe" src="/_Incapsula_Resource?CWUDNSAI=23&amp;incident_id=1-2&amp;edet=15&amp;mth=GET" frameborder="0" width="100%" height="100%">` +
				`Request unsuccessful. Incapsula incident ID: 1-2</iframe></body></html>`,
			botCheck: true,
		},
		{
			name: "full page with the script of the check and without the schedule",
			html: `<html><head>` + checkScript + `</head><body>` + strings.Repeat("<p>Графік</p>", 1000) + `</body></html>`,
		},
		{
			name: "small page of another kind",
			html: `<html><body>502 Bad Gateway</body></html>`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParsePage(tc.html, validReadAt)
			if err == nil || errors.Is(err, ErrBotCheck) != tc.botCheck {
				t.Fatalf("ParsePage: got error %v, want the bot check %v", err, tc.botCheck)
			}
		})
	}
}

func TestParsePage_RejectsInvalidPages(t *testing.T) {
	elevenGroups := strings.Replace(makeDay(nil), fmt.Sprintf(`,"GPV6.2":%s`, makeHours(nil)), "", 1)
	extraGroup := strings.Replace(makeDay(nil), `"GPV6.2"`, `"GPV7.1"`, 1)
	twentyThreeHours := strings.Replace(makeHours(nil), `,"24":"yes"`, "", 1)
	unknownValue := makeHours(map[int]string{7: "off"})

	cases := []struct {
		name   string
		html   string
		readAt time.Time
	}{
		{
			name:   "empty page",
			html:   "",
			readAt: validReadAt,
		},
		{
			name:   "check page stub without DisconSchedule.fact",
			html:   `<html><head><meta name="robots" content="noindex,nofollow"><script src="/_Incapsula_Resource"></script></head><body></body></html>`,
			readAt: validReadAt,
		},
		{
			name:   "no schedule and a banner about something else",
			html:   `<html><body><div class="m-attention__text">Ми проводимо технічні роботи.</div></body></html>`,
			readAt: validReadAt,
		},
		{
			name:   "emergency banner on a page whose script has changed",
			html:   `<html><body>` + emergencyBanner + `<script>DisconSchedule.facts = {};</script></body></html>`,
			readAt: validReadAt,
		},
		{
			name:   "truncated fact object",
			html:   `<script>DisconSchedule.fact = {"update":"26.12.2026 07:38","today":1798236000</script>`,
			readAt: validReadAt,
		},
		{
			name:   "yesterday page after Kyiv midnight",
			html:   makeHTML(fmt.Sprintf(`{"update":"26.12.2026 23:55","today":%s,"data":[]}`, todayKey), ""),
			readAt: time.Date(2026, 12, 26, 22, 1, 0, 0, time.UTC), // 2026-12-27 00:01 Kyiv
		},
		{
			name:   "today not midnight in Kyiv",
			html:   makeHTML(`{"update":"26.12.2026 07:38","today":1798236060,"data":[]}`, ""),
			readAt: validReadAt,
		},
		{
			name:   "data key not midnight in Kyiv",
			html:   makeHTML(fmt.Sprintf(`{"update":"26.12.2026 07:38","today":%s,"data":{"1798236060":%s}}`, todayKey, makeDay(nil)), ""),
			readAt: validReadAt,
		},
		{
			name:   "data is null",
			html:   makeHTML(fmt.Sprintf(`{"update":"26.12.2026 07:38","today":%s,"data":null}`, todayKey), ""),
			readAt: validReadAt,
		},
		{
			name:   "data is non-empty array",
			html:   makeHTML(fmt.Sprintf(`{"update":"26.12.2026 07:38","today":%s,"data":[1]}`, todayKey), ""),
			readAt: validReadAt,
		},
		{
			name:   "only 11 groups",
			html:   makeHTML(fmt.Sprintf(`{"update":"26.12.2026 07:38","today":%s,"data":{"%s":%s}}`, todayKey, todayKey, elevenGroups), ""),
			readAt: validReadAt,
		},
		{
			name:   "unexpected group name",
			html:   makeHTML(fmt.Sprintf(`{"update":"26.12.2026 07:38","today":%s,"data":{"%s":%s}}`, todayKey, todayKey, extraGroup), ""),
			readAt: validReadAt,
		},
		{
			name:   "only 23 hours",
			html:   makeHTML(fmt.Sprintf(`{"update":"26.12.2026 07:38","today":%s,"data":{"%s":%s}}`, todayKey, todayKey, makeDay(map[string]string{"GPV3.1": twentyThreeHours})), ""),
			readAt: validReadAt,
		},
		{
			name:   "unknown hour value",
			html:   makeHTML(fmt.Sprintf(`{"update":"26.12.2026 07:38","today":%s,"data":{"%s":%s}}`, todayKey, todayKey, makeDay(map[string]string{"GPV3.1": unknownValue})), ""),
			readAt: validReadAt,
		},
		{
			name:   "invalid update timestamp",
			html:   makeHTML(fmt.Sprintf(`{"update":"сьогодні","today":%s,"data":[]}`, todayKey), ""),
			readAt: validReadAt,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParsePage(tc.html, tc.readAt); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}
