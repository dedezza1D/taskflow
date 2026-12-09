// Package extract finds the personal data a validated pattern cannot see —
// names, addresses, health and the other special categories — with a local
// language model. The model proposes each finding as a verbatim quote; only
// quotes that occur in the text survive, and they leave this package as
// positions, never as text.
package extract

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/dedezza1D/taskflow/internal/llm"
	"github.com/dedezza1D/taskflow/internal/pii"
)

// Version names the prompt and the schema; changing either must bump it.
const Version = "extract-v1"

const (
	PersonName         = "person_name"
	PostalAddress      = "postal_address"
	DateOfBirth        = "date_of_birth"
	HealthData         = "health_data"
	RacialEthnicOrigin = "racial_ethnic_origin"
	PoliticalOpinion   = "political_opinion"
	ReligiousBelief    = "religious_belief"
	UnionMembership    = "union_membership"
	SexLifeOrientation = "sex_life_orientation"
	GeneticData        = "genetic_data"
	BiometricData      = "biometric_data"
)

var Categories = []string{
	PersonName, PostalAddress, DateOfBirth,
	HealthData, RacialEthnicOrigin, PoliticalOpinion, ReligiousBelief,
	UnionMembership, SexLifeOrientation, GeneticData, BiometricData,
}

// Special reports special-category data (GDPR Art. 9(1)), which is also the
// LGPD's sensitive data (Art. 5º II): the two lists coincide.
func Special(category string) bool {
	switch category {
	case PersonName, PostalAddress, DateOfBirth:
		return false
	}
	return slices.Contains(Categories, category)
}

var (
	DocumentTypes = []string{"employment_contract", "lease_agreement", "service_agreement", "medical_record",
		"school_record", "bank_form", "invoice", "identity_document", "other"}
	DataSubjects = []string{"employee", "customer", "patient", "student", "minor", "tenant", "other"}
	Purposes     = []string{"employment", "service_provision", "healthcare", "education", "financial_services",
		"marketing", "legal_compliance", "other"}
	LawfulBases = []string{"consent", "contract", "legal_obligation", "vital_interests", "public_task",
		"legitimate_interests", "other"}
)

// Clause is present only with evidence: a clause the model could not quote
// from the text does not count as stated.
type Clause struct {
	Present  bool         `json:"present"`
	Evidence *pii.Finding `json:"evidence,omitempty"`
}

type Attributes struct {
	DocumentType          string   `json:"document_type"`
	DataSubjects          []string `json:"data_subjects"`
	Purposes              []string `json:"purposes"`
	LawfulBases           []string `json:"lawful_bases"`
	InternationalTransfer Clause   `json:"international_transfer"`
	RetentionPeriod       Clause   `json:"retention_period"`
}

const (
	DiscardUngrounded        = "ungrounded"
	DiscardOverlapsValidated = "overlaps_validated"
	DiscardUnknownLabel      = "unknown_label"
)

type Result struct {
	Findings   []pii.Finding
	Attributes Attributes
	Model      string
	// Skipped windows were past MaxWindows and never read; Unparsed answers
	// could not be read even after the retry.
	Windows, Skipped, Unparsed int
	Discarded                  map[string]int
	InputTokens, OutputTokens  int
}

func (r *Result) Complete() bool { return r.Skipped == 0 && r.Unparsed == 0 }

type Model interface {
	Chat(ctx context.Context, req llm.Request) (*llm.Response, error)
}

type Options struct {
	WindowBytes int
	MaxWindows  int
}

type Extractor struct {
	model Model
	opts  Options
}

func New(model Model, opts Options) *Extractor {
	if opts.WindowBytes <= 0 {
		opts.WindowBytes = 6000
	}
	if opts.MaxWindows <= 0 {
		opts.MaxWindows = 16
	}
	return &Extractor{model: model, opts: opts}
}

type span struct{ start, end int }

type run struct {
	text      string
	loc       *pii.Locator
	validated []span
	seen      map[pii.Finding]bool
	res       *Result

	subjects, purposes, bases map[string]bool
}

// Extract reads text window by window. A model span overlapping one of the
// validated findings is dropped, so a check-digit result is never relabelled.
// A model error is returned for the caller to retry; an answer that cannot be
// read is not an error, it is counted in Unparsed.
func (e *Extractor) Extract(ctx context.Context, text string, validated []pii.Finding) (*Result, error) {
	r := &run{
		text:     text,
		loc:      pii.NewLocator(text),
		seen:     map[pii.Finding]bool{},
		res:      &Result{Discarded: map[string]int{}},
		subjects: map[string]bool{},
		purposes: map[string]bool{},
		bases:    map[string]bool{},
	}
	for _, f := range validated {
		if start := r.loc.Offset(f); start >= 0 {
			r.validated = append(r.validated, span{start, start + f.Length})
		}
	}

	windows := splitWindows(text, e.opts.WindowBytes)
	r.res.Windows = len(windows)
	if len(windows) > e.opts.MaxWindows {
		r.res.Skipped = len(windows) - e.opts.MaxWindows
		windows = windows[:e.opts.MaxWindows]
	}
	for _, w := range windows {
		if err := e.read(ctx, r, w, true); err != nil {
			return nil, err
		}
	}
	return r.finish(), nil
}

func (e *Extractor) read(ctx context.Context, r *run, w span, retry bool) error {
	resp, err := e.model.Chat(ctx, llm.Request{
		System: systemPrompt,
		User:   userPrompt(r.text[w.start:w.end]),
		Schema: answerSchema,
	})
	if err != nil {
		return err
	}
	r.res.Model = resp.Model
	r.res.InputTokens += resp.InputTokens
	r.res.OutputTokens += resp.OutputTokens

	var a answer
	if resp.Truncated || json.Unmarshal(resp.Content, &a) != nil {
		// Usually an answer cut off at the token limit: half the text needs
		// half the answer.
		if mid := cut(r.text, w.start, (w.start+w.end)/2); retry && mid > w.start && mid < w.end {
			if err := e.read(ctx, r, span{w.start, mid}, false); err != nil {
				return err
			}
			return e.read(ctx, r, span{mid, w.end}, false)
		}
		r.res.Unparsed++
		return nil
	}
	r.absorb(w, &a)
	return nil
}

func (r *run) absorb(w span, a *answer) {
	for _, p := range a.Findings {
		if !slices.Contains(Categories, p.Category) {
			r.res.Discarded[DiscardUnknownLabel]++
			continue
		}
		found := locate(r.text, w, p.Quote)
		if len(found) == 0 {
			r.res.Discarded[DiscardUngrounded]++
			continue
		}
		for _, s := range found {
			if r.overlapsValidated(s) {
				r.res.Discarded[DiscardOverlapsValidated]++
				continue
			}
			f := r.loc.Finding(p.Category, s.start, s.end)
			if !r.seen[f] {
				r.seen[f] = true
				r.res.Findings = append(r.res.Findings, f)
			}
		}
	}

	attrs := &r.res.Attributes
	switch {
	case !slices.Contains(DocumentTypes, a.DocumentType):
		if a.DocumentType != "" {
			r.res.Discarded[DiscardUnknownLabel]++
		}
	case attrs.DocumentType == "" || attrs.DocumentType == "other":
		attrs.DocumentType = a.DocumentType
	}
	r.collect(r.subjects, a.DataSubjects, DataSubjects)
	r.collect(r.purposes, a.Purposes, Purposes)
	r.collect(r.bases, a.LawfulBases, LawfulBases)
	r.clause(&attrs.InternationalTransfer, w, a.InternationalTransfer, "international_transfer")
	r.clause(&attrs.RetentionPeriod, w, a.RetentionPeriod, "retention_period")
}

func (r *run) collect(into map[string]bool, values, allowed []string) {
	for _, v := range values {
		if slices.Contains(allowed, v) {
			into[v] = true
		} else {
			r.res.Discarded[DiscardUnknownLabel]++
		}
	}
}

func (r *run) clause(c *Clause, w span, a clauseAnswer, name string) {
	if !a.Present || c.Present {
		return
	}
	found := locate(r.text, w, a.Quote)
	if len(found) == 0 {
		r.res.Discarded[DiscardUngrounded]++
		return
	}
	f := r.loc.Finding(name, found[0].start, found[0].end)
	*c = Clause{Present: true, Evidence: &f}
}

func (r *run) overlapsValidated(s span) bool {
	for _, v := range r.validated {
		if s.start < v.end && v.start < s.end {
			return true
		}
	}
	return false
}

func (r *run) finish() *Result {
	sort.Slice(r.res.Findings, func(i, j int) bool {
		a, b := r.res.Findings[i], r.res.Findings[j]
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		if a.Start != b.Start {
			return a.Start < b.Start
		}
		return a.Category < b.Category
	})
	r.res.Attributes.DataSubjects = sortedKeys(r.subjects)
	r.res.Attributes.Purposes = sortedKeys(r.purposes)
	r.res.Attributes.LawfulBases = sortedKeys(r.bases)
	return r.res
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// minQuoteBytes keeps a one- or two-letter quote from marking half the text.
const minQuoteBytes = 3

const maxMatchesPerQuote = 64

// locate finds every place in the window where quote occurs as whole words.
// Runs of whitespace may differ: models normalise line breaks and double
// spaces when they copy text.
func locate(text string, w span, quote string) []span {
	words := strings.Fields(quote)
	if len(strings.Join(words, "")) < minQuoteBytes {
		return nil
	}
	for i, word := range words {
		words[i] = regexp.QuoteMeta(word)
	}
	re, err := regexp.Compile(strings.Join(words, `\s+`))
	if err != nil {
		return nil
	}
	var out []span
	for _, m := range re.FindAllStringIndex(text[w.start:w.end], maxMatchesPerQuote) {
		s := span{w.start + m[0], w.start + m[1]}
		if wholeWords(text, s) {
			out = append(out, s)
		}
	}
	return out
}

// wholeWords rejects a match that starts or ends inside a word, so "Ana" does
// not mark the start of "Anastácia".
func wholeWords(text string, s span) bool {
	if s.start > 0 {
		before, _ := utf8.DecodeLastRuneInString(text[:s.start])
		first, _ := utf8.DecodeRuneInString(text[s.start:])
		if wordRune(before) && wordRune(first) {
			return false
		}
	}
	if s.end < len(text) {
		last, _ := utf8.DecodeLastRuneInString(text[:s.end])
		after, _ := utf8.DecodeRuneInString(text[s.end:])
		if wordRune(last) && wordRune(after) {
			return false
		}
	}
	return true
}

func wordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

func splitWindows(text string, size int) []span {
	var out []span
	for start := 0; start < len(text); {
		end := cut(text, start, start+size)
		if end <= start {
			end = min(start+size, len(text))
			for end < len(text) && !utf8.RuneStart(text[end]) {
				end++
			}
		}
		out = append(out, span{start, end})
		start = end
	}
	return out
}

// cut picks where a window starting at start and allowed to reach limit
// should end: the last line break in its second half, else the last space,
// else limit moved back to a rune boundary.
func cut(text string, start, limit int) int {
	if limit >= len(text) {
		return len(text)
	}
	half := start + (limit-start)/2
	if i := strings.LastIndexByte(text[half:limit], '\n'); i >= 0 {
		return half + i + 1
	}
	if i := strings.LastIndexByte(text[half:limit], ' '); i >= 0 {
		return half + i + 1
	}
	for limit > start && !utf8.RuneStart(text[limit]) {
		limit--
	}
	return limit
}
