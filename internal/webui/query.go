package webui

import (
	"strconv"
	"strings"
)

// searchQuery is the parsed form of a GitHub-style filter such as
// `is:issue is:open label:"needs:human" author:alice flaky test`.
type searchQuery struct {
	State      string // open, closed, all; for pulls also merged
	Labels     []string
	NotLabels  []string
	NoLabel    bool
	Author     string
	Assignee   string
	NoAssignee bool
	Words      []string
	Sort       string
	tokens     []string
}

func tokenize(q string) []string {
	var out []string
	var cur strings.Builder
	quoted := false
	for _, r := range q {
		switch {
		case r == '"':
			quoted = !quoted
			cur.WriteRune(r)
		case (r == ' ' || r == '\t' || r == '\n') && !quoted:
			if cur.Len() > 0 {
				out = append(out, cur.String())
				cur.Reset()
			}
		default:
			cur.WriteRune(r)
		}
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

func unquote(s string) string {
	return strings.Trim(s, `"`)
}

func parseQuery(q string) searchQuery {
	s := searchQuery{State: "all", Sort: "created-desc"}
	s.tokens = tokenize(q)
	for _, t := range s.tokens {
		key, value, ok := strings.Cut(t, ":")
		value = unquote(value)
		if !ok || value == "" {
			s.Words = append(s.Words, unquote(t))
			continue
		}
		switch strings.ToLower(key) {
		case "is", "state":
			switch v := strings.ToLower(value); v {
			case "open", "closed", "merged":
				s.State = v
			case "unmerged":
				s.State = "unmerged"
			}
		case "label":
			s.Labels = append(s.Labels, value)
		case "-label":
			s.NotLabels = append(s.NotLabels, value)
		case "no":
			switch strings.ToLower(value) {
			case "label":
				s.NoLabel = true
			case "assignee":
				s.NoAssignee = true
			}
		case "author":
			s.Author = value
		case "assignee":
			s.Assignee = value
		case "sort":
			switch v := strings.ToLower(value); v {
			case "created-desc", "created-asc", "updated-desc", "updated-asc", "comments-desc":
				s.Sort = v
			}
		default:
			s.Words = append(s.Words, unquote(t))
		}
	}
	return s
}

// with returns q with every token whose qualifier is one of drop removed and
// add appended, keeping the rest of the user's filter intact.
func with(q string, drop []string, add ...string) string {
	var out []string
	for _, t := range tokenize(q) {
		key, value, ok := strings.Cut(t, ":")
		skip := false
		if ok {
			for _, d := range drop {
				dk, dv, hasValue := strings.Cut(d, ":")
				if strings.EqualFold(key, dk) && (!hasValue || strings.EqualFold(unquote(value), dv)) {
					skip = true
				}
			}
		}
		if !skip {
			out = append(out, t)
		}
	}
	for _, a := range add {
		if a != "" {
			out = append(out, a)
		}
	}
	return strings.Join(out, " ")
}

// qualifier renders key:value, quoting values with spaces or colons.
func qualifier(key, value string) string {
	if strings.ContainsAny(value, " \t:") {
		return key + `:"` + strings.ReplaceAll(value, `"`, "") + `"`
	}
	return key + ":" + value
}

// likePattern escapes a search word for a LIKE ... ESCAPE '\' clause.
func likePattern(word string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return "%" + r.Replace(word) + "%"
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
