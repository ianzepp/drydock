package webui

import (
	"bytes"
	"fmt"
	"hash/fnv"
	"html"
	"html/template"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

var funcs = template.FuncMap{
	"icon":       icon,
	"ago":        ago,
	"labelStyle": labelStyle,
	"avatar":     avatar,
	"initial":    initial,
	"md":         markdown,
	"short":      shortSHA,
	"plural":     plural,
	"add":        func(a, b int) int { return a + b },
	"pct": func(done, total int) int {
		if total == 0 {
			return 0
		}
		return done * 100 / total
	},
	"widthPct": func(done, total int) template.CSS {
		w := 0
		if total > 0 {
			w = done * 100 / total
		}
		return template.CSS("width:" + strconv.Itoa(w) + "%")
	},
	"duration": duration,
	"bytes":    humanBytes,
	"title":    titleCase,
}

// icon returns one of a fixed set of trusted 16px SVG glyphs.
func icon(name string) template.HTML {
	body, ok := icons[name]
	if !ok {
		return ""
	}
	return template.HTML(`<svg class="octicon icon-` + name + `" viewBox="0 0 16 16" width="16" height="16" aria-hidden="true" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round">` + body + `</svg>`)
}

var icons = map[string]string{
	"issue-open":   `<circle cx="8" cy="8" r="6.25"/><circle cx="8" cy="8" r="1.25" fill="currentColor" stroke="none"/>`,
	"issue-closed": `<circle cx="8" cy="8" r="6.25"/><path d="M5.25 8.25l1.9 1.9 3.6-3.9"/>`,
	"issue-np":     `<circle cx="8" cy="8" r="6.25"/><path d="M3.75 12.25l8.5-8.5"/>`,
	"pr-open":      `<circle cx="4" cy="3.5" r="1.75"/><circle cx="4" cy="12.5" r="1.75"/><circle cx="12" cy="12.5" r="1.75"/><path d="M4 5.25v5.5M12 10.75V6.5a2 2 0 0 0-2-2H7.5M9 3L7.5 4.5 9 6"/>`,
	"pr-merged":    `<circle cx="4" cy="3.5" r="1.75"/><circle cx="4" cy="12.5" r="1.75"/><circle cx="12" cy="9.5" r="1.75"/><path d="M4 5.25v5.5M4 5.5c0 2.75 2.25 4 6.25 4"/>`,
	"pr-closed":    `<circle cx="4" cy="3.5" r="1.75"/><circle cx="4" cy="12.5" r="1.75"/><circle cx="12" cy="12.5" r="1.75"/><path d="M4 5.25v5.5M12 8.5v2.25M10.5 2.5l3 3M13.5 2.5l-3 3"/>`,
	"pr-draft":     `<circle cx="4" cy="3.5" r="1.75"/><circle cx="4" cy="12.5" r="1.75"/><circle cx="12" cy="12.5" r="1.75"/><path d="M4 5.25v5.5M12 3v.5M12 6.5v.5M12 9.5v.5"/>`,
	"comment":      `<path d="M2.25 3.25a1 1 0 0 1 1-1h9.5a1 1 0 0 1 1 1v6.5a1 1 0 0 1-1 1H7.5l-3 2.75v-2.75H3.25a1 1 0 0 1-1-1z"/>`,
	"repo":         `<path d="M3 13V3.5A1.5 1.5 0 0 1 4.5 2h8.25v9.5H4.5A1.5 1.5 0 0 0 3 13zm0 0a1.5 1.5 0 0 0 1.5 1.5h1.25M8.25 14.5h4.5v-3"/>`,
	"lock":         `<rect x="3" y="7" width="10" height="7" rx="1.25"/><path d="M5.5 7V5a2.5 2.5 0 0 1 5 0v2"/>`,
	"check":        `<path d="M3 8.5l3.25 3.25L13 5"/>`,
	"x":            `<path d="M4 4l8 8M12 4l-8 8"/>`,
	"dot":          `<circle cx="8" cy="8" r="3.5" fill="currentColor" stroke="none"/>`,
	"skip":         `<circle cx="8" cy="8" r="6.25"/><path d="M5.5 8h5"/>`,
	"tag":          `<path d="M2.25 2.25h5.5l6 6-5.5 5.5-6-6z"/><circle cx="5.25" cy="5.25" r="1" fill="currentColor" stroke="none"/>`,
	"gear":         `<circle cx="8" cy="8" r="2.25"/><path d="M8 1.75v1.5M8 12.75v1.5M1.75 8h1.5M12.75 8h1.5M3.6 3.6l1.05 1.05M11.35 11.35l1.05 1.05M3.6 12.4l1.05-1.05M11.35 4.65l1.05-1.05"/>`,
	"file":         `<path d="M3.75 1.75h5.5l3 3v9.5h-8.5z"/><path d="M9.25 1.75v3h3"/>`,
	"dir":          `<path d="M1.75 3.25a1 1 0 0 1 1-1h3.5l1.5 1.75h5.5a1 1 0 0 1 1 1v7.75a1 1 0 0 1-1 1H2.75a1 1 0 0 1-1-1z" fill="currentColor" fill-opacity=".35"/>`,
	"code":         `<path d="M5.5 4L1.75 8l3.75 4M10.5 4l3.75 4-3.75 4"/>`,
	"play":         `<circle cx="8" cy="8" r="6.25"/><path d="M6.5 5.5v5l4-2.5z" fill="currentColor"/>`,
	"branch":       `<circle cx="4.5" cy="3.5" r="1.5"/><circle cx="4.5" cy="12.5" r="1.5"/><circle cx="11.5" cy="5" r="1.5"/><path d="M4.5 5v6M11.5 6.5c0 3-7 2-7 4.5"/>`,
	"commit":       `<circle cx="8" cy="8" r="2.5"/><path d="M1 8h4.5M10.5 8H15"/>`,
	"clock":        `<circle cx="8" cy="8" r="6.25"/><path d="M8 4.5V8l2.5 1.5"/>`,
	"people":       `<circle cx="6" cy="5" r="2.25"/><path d="M1.75 13.5c0-2.5 2-4 4.25-4s4.25 1.5 4.25 4M10.75 3a2.25 2.25 0 0 1 0 4.25M12 9.75c1.5.5 2.25 1.75 2.25 3.75"/>`,
	"eye":          `<path d="M1.5 8S4 3.25 8 3.25 14.5 8 14.5 8 12 12.75 8 12.75 1.5 8 1.5 8z"/><circle cx="8" cy="8" r="2"/>`,
	"pencil":       `<path d="M11 2.5l2.5 2.5-8 8H3v-2.5z"/>`,
	"trash":        `<path d="M2.5 4h11M6 4V2.5h4V4M4 4l.75 9.5h6.5L12 4"/>`,
	"kebab":        `<circle cx="3" cy="8" r="1" fill="currentColor"/><circle cx="8" cy="8" r="1" fill="currentColor"/><circle cx="13" cy="8" r="1" fill="currentColor"/>`,
	"search":       `<circle cx="7" cy="7" r="4.5"/><path d="M10.5 10.5l3.5 3.5"/>`,
	"plus":         `<path d="M8 2.5v11M2.5 8h11"/>`,
	"blocked":      `<circle cx="8" cy="8" r="6.25"/><path d="M3.6 3.6l8.8 8.8"/>`,
	"subissue":     `<path d="M3 2.5v6.5a1.5 1.5 0 0 0 1.5 1.5H9"/><circle cx="11.25" cy="10.5" r="2.25"/>`,
	"link":         `<path d="M6.75 9.25a3 3 0 0 0 4.25 0l2-2a3 3 0 0 0-4.25-4.25l-.75.75M9.25 6.75a3 3 0 0 0-4.25 0l-2 2a3 3 0 0 0 4.25 4.25l.75-.75"/>`,
	"review":       `<circle cx="8" cy="8" r="6.25"/><path d="M5.25 8.25l1.9 1.9 3.6-3.9"/>`,
	"changes":      `<path d="M8 2v12M2 8h12"/>`,
	"drydock":      `<path d="M1.5 9.5h13l-1.75 3.75H3.25z" fill="currentColor" stroke="none"/><path d="M4 9.5V4.75h8V9.5M6.25 4.75V2.75h3.5v2M1 14.75h14"/>`,
}

// ago renders a timestamp as GitHub-style relative text with the exact time
// in the tooltip.
func ago(ts string) template.HTML {
	t, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		if ts == "" {
			return ""
		}
		return template.HTML(html.EscapeString(ts))
	}
	return template.HTML(`<time datetime="` + html.EscapeString(t.UTC().Format(time.RFC3339)) + `" title="` + html.EscapeString(t.UTC().Format("Jan 2, 2006, 15:04 MST")) + `">` + html.EscapeString(relative(t, time.Now())) + `</time>`)
}

func relative(t, now time.Time) string {
	d := now.Sub(t)
	switch {
	case d < 0:
		return "on " + t.UTC().Format("Jan 2, 2006")
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return plural(int(d/time.Minute), "minute") + " ago"
	case d < 24*time.Hour:
		return plural(int(d/time.Hour), "hour") + " ago"
	case d < 48*time.Hour:
		return "yesterday"
	case d < 30*24*time.Hour:
		return plural(int(d/(24*time.Hour)), "day") + " ago"
	case t.Year() == now.Year():
		return "on " + t.UTC().Format("Jan 2")
	default:
		return "on " + t.UTC().Format("Jan 2, 2006")
	}
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return strconv.Itoa(n) + " " + word + "s"
}

func duration(start, end string) string {
	a, err1 := time.Parse(time.RFC3339, start)
	b, err2 := time.Parse(time.RFC3339, end)
	if err1 != nil || err2 != nil || b.Before(a) {
		return ""
	}
	d := b.Sub(a).Round(time.Second)
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm %ds", int(d.Minutes()), int(d.Seconds())%60)
	}
	return fmt.Sprintf("%dh %dm", int(d.Hours()), int(d.Minutes())%60)
}

func humanBytes(n int64) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%d Bytes", n)
	case n < 1024*1024:
		return fmt.Sprintf("%.1f KB", float64(n)/1024)
	default:
		return fmt.Sprintf("%.1f MB", float64(n)/(1024*1024))
	}
}

func titleCase(s string) string {
	s = strings.ReplaceAll(s, "_", " ")
	if s == "" {
		return s
	}
	r, size := utf8.DecodeRuneInString(s)
	return string(unicode.ToUpper(r)) + s[size:]
}

func shortSHA(s string) string {
	if len(s) > 7 {
		return s[:7]
	}
	return s
}

var hexColor = regexp.MustCompile(`^[0-9a-fA-F]{6}$`)

// labelStyle colors a label chip from its stored hex color, choosing readable text.
func labelStyle(color string) template.CSS {
	if !hexColor.MatchString(color) {
		color = "ededed"
	}
	v, _ := strconv.ParseUint(color, 16, 32)
	r, g, b := float64(v>>16&255), float64(v>>8&255), float64(v&255)
	text := "#1f2328"
	if (0.299*r + 0.587*g + 0.114*b) < 150 {
		text = "#ffffff"
	}
	return template.CSS("background-color:#" + strings.ToLower(color) + ";color:" + text)
}

var avatarColors = []string{"#0969da", "#1a7f37", "#8250df", "#bf3989", "#bc4c00", "#0a7b83", "#6639ba", "#cf222e", "#4d2d00", "#57606a"}

// avatar picks a stable background color for a login's initial badge.
func avatar(login string) template.CSS {
	h := fnv.New32a()
	_, _ = h.Write([]byte(strings.ToLower(login)))
	return template.CSS("background-color:" + avatarColors[h.Sum32()%uint32(len(avatarColors))])
}

func initial(login string) string {
	for _, r := range login {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return strings.ToUpper(string(r))
		}
	}
	return "?"
}

// markdown renders GitHub-flavored Markdown with raw HTML and unsafe link
// schemes suppressed, turning #123 into a link inside base.
func markdown(base, src string) template.HTML {
	if strings.TrimSpace(src) == "" {
		return ""
	}
	ctx := parser.NewContext()
	ctx.Set(issueBaseKey, base)
	var buf bytes.Buffer
	if err := md.Convert([]byte(src), &buf, parser.WithContext(ctx)); err != nil {
		return template.HTML("<pre>" + html.EscapeString(src) + "</pre>")
	}
	return template.HTML(buf.String())
}

var md = goldmark.New(
	goldmark.WithExtensions(extension.GFM),
	goldmark.WithParserOptions(parser.WithInlineParsers(util.Prioritized(issueRefParser{}, 999))),
)

var issueBaseKey = parser.NewContextKey()

// issueRefParser links #123 references the way GitHub does.
type issueRefParser struct{}

func (issueRefParser) Trigger() []byte { return []byte{'#'} }

func (issueRefParser) Parse(parent ast.Node, block text.Reader, pc parser.Context) ast.Node {
	base, _ := pc.Get(issueBaseKey).(string)
	if base == "" {
		return nil
	}
	if prev := block.PrecendingCharacter(); unicode.IsLetter(prev) || unicode.IsDigit(prev) || prev == '_' || prev == '&' || prev == '/' {
		return nil
	}
	line, seg := block.PeekLine()
	i := 1
	for i < len(line) && line[i] >= '0' && line[i] <= '9' {
		i++
	}
	if i == 1 || i > 10 {
		return nil
	}
	if i < len(line) {
		if r, _ := utf8.DecodeRune(line[i:]); unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			return nil
		}
	}
	link := ast.NewLink()
	link.Destination = []byte(base + "/issues/" + string(line[1:i]))
	link.SetAttributeString("class", []byte("issue-link"))
	link.AppendChild(link, ast.NewTextSegment(text.NewSegment(seg.Start, seg.Start+i)))
	block.Advance(i)
	return link
}

// stateIcon picks the icon, color class and badge text for a thread's state.
func stateIcon(kind, state, reason string, merged, draft bool) (string, string, string) {
	if kind == "pull" {
		switch {
		case merged:
			return "pr-merged", "done", "Merged"
		case state == "closed":
			return "pr-closed", "closed", "Closed"
		case draft:
			return "pr-draft", "draft", "Draft"
		default:
			return "pr-open", "open", "Open"
		}
	}
	switch {
	case state == "open":
		return "issue-open", "open", "Open"
	case reason == "not_planned":
		return "issue-np", "draft", "Closed"
	default:
		return "issue-closed", "done", "Closed"
	}
}
