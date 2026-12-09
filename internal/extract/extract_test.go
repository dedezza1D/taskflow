package extract

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/dedezza1D/taskflow/internal/llm"
	"github.com/dedezza1D/taskflow/internal/pii"
)

// stub answers each call from the window text it was given.
type stub func(window string) (*llm.Response, error)

func (s stub) Chat(_ context.Context, req llm.Request) (*llm.Response, error) {
	return s(strings.TrimSuffix(strings.TrimPrefix(req.User, "Document:\n<<<\n"), "\n>>>"))
}

func reply(a answer) (*llm.Response, error) {
	data, err := json.Marshal(a)
	if err != nil {
		return nil, err
	}
	return &llm.Response{Content: data, Model: "fake", InputTokens: 10, OutputTokens: 5}, nil
}

func always(a answer) stub { return func(string) (*llm.Response, error) { return reply(a) } }

func finds(pairs ...string) []proposal {
	var out []proposal
	for i := 0; i+1 < len(pairs); i += 2 {
		out = append(out, proposal{Category: pairs[i], Quote: pairs[i+1]})
	}
	return out
}

func extractWith(t *testing.T, m Model, opts Options, text string, validated []pii.Finding) *Result {
	t.Helper()
	res, err := New(m, opts).Extract(context.Background(), text, validated)
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	return res
}

const (
	line2    = "Empregada: Maria da Silva, CPF 529.982.247-25"
	line3    = "Afastamento por diabetes tipo 2."
	contract = "Contrato de trabalho\n" + line2 + "\n" + line3 + "\n"
)

func TestQuotesBecomePositionsNotText(t *testing.T) {
	res := extractWith(t, always(answer{
		Findings:     finds(PersonName, "Maria da Silva", HealthData, "diabetes tipo 2"),
		DocumentType: "employment_contract",
	}), Options{}, contract, nil)

	name, health := strings.Index(line2, "Maria da Silva"), strings.Index(line3, "diabetes tipo 2")
	want := []pii.Finding{
		{Category: PersonName, Line: 2, Start: name, End: name + 14, Length: 14},
		{Category: HealthData, Line: 3, Start: health, End: health + 15, Length: 15},
	}
	if !slices.Equal(res.Findings, want) {
		t.Fatalf("findings = %+v, want %+v", res.Findings, want)
	}
	data, _ := json.Marshal(res)
	for _, value := range []string{"Maria", "diabetes"} {
		if strings.Contains(string(data), value) {
			t.Fatalf("result carries %q", value)
		}
	}
}

func TestQuoteNotInTheTextIsDiscarded(t *testing.T) {
	res := extractWith(t, always(answer{Findings: finds(PersonName, "João Pereira")}), Options{}, contract, nil)
	if len(res.Findings) != 0 || res.Discarded[DiscardUngrounded] != 1 {
		t.Fatalf("findings = %+v, discarded = %v", res.Findings, res.Discarded)
	}
}

func TestQuoteMayDifferInWhitespace(t *testing.T) {
	text := "Nome: Maria\n  da Silva\n"
	res := extractWith(t, always(answer{Findings: finds(PersonName, "Maria da Silva")}), Options{}, text, nil)
	if len(res.Findings) != 1 || res.Findings[0].Line != 1 || res.Findings[0].Length != len("Maria\n  da Silva") {
		t.Fatalf("findings = %+v", res.Findings)
	}
}

func TestQuoteMarksEveryMentionButNotPartsOfWords(t *testing.T) {
	text := "Ana assinou. Anastácia não. Testemunha: Ana.\n"
	res := extractWith(t, always(answer{Findings: finds(PersonName, "Ana")}), Options{}, text, nil)
	var starts []int
	for _, f := range res.Findings {
		starts = append(starts, f.Start)
	}
	if want := []int{0, strings.LastIndex(text, "Ana")}; !slices.Equal(starts, want) {
		t.Fatalf("starts = %v, want %v", starts, want)
	}
}

func TestModelCannotRelabelAValidatedFinding(t *testing.T) {
	validated := pii.Detect(contract)
	if len(validated) == 0 {
		t.Fatal("precondition: the CPF must be detected")
	}
	res := extractWith(t, always(answer{Findings: finds(PersonName, "529.982.247-25")}), Options{}, contract, validated)
	if len(res.Findings) != 0 || res.Discarded[DiscardOverlapsValidated] != 1 {
		t.Fatalf("findings = %+v, discarded = %v", res.Findings, res.Discarded)
	}
}

func TestUnknownLabelsAreCounted(t *testing.T) {
	res := extractWith(t, always(answer{
		Findings:     finds("salary", "Maria da Silva"),
		DocumentType: "poem",
		DataSubjects: []string{"employee", "alien"},
	}), Options{}, contract, nil)
	if len(res.Findings) != 0 || res.Discarded[DiscardUnknownLabel] != 3 {
		t.Fatalf("findings = %+v, discarded = %v", res.Findings, res.Discarded)
	}
	if res.Attributes.DocumentType != "" || !slices.Equal(res.Attributes.DataSubjects, []string{"employee"}) {
		t.Fatalf("attributes = %+v", res.Attributes)
	}
}

func TestClauseCountsOnlyWithEvidence(t *testing.T) {
	text := "Os dados serão transferidos para servidores nos Estados Unidos.\n"
	res := extractWith(t, always(answer{
		InternationalTransfer: clauseAnswer{Present: true, Quote: "transferidos para servidores nos Estados Unidos"},
		RetentionPeriod:       clauseAnswer{Present: true, Quote: "guardados por cinco anos"},
	}), Options{}, text, nil)

	transfer := res.Attributes.InternationalTransfer
	if !transfer.Present || transfer.Evidence == nil || transfer.Evidence.Start != strings.Index(text, "transferidos") {
		t.Fatalf("transfer = %+v", transfer)
	}
	if res.Attributes.RetentionPeriod.Present || res.Discarded[DiscardUngrounded] != 1 {
		t.Fatalf("an unquotable clause must not count: %+v, %v", res.Attributes.RetentionPeriod, res.Discarded)
	}
}

func TestDocumentTypePrefersASpecificAnswer(t *testing.T) {
	calls := 0
	m := stub(func(string) (*llm.Response, error) {
		calls++
		if calls == 1 {
			return reply(answer{DocumentType: "other"})
		}
		return reply(answer{DocumentType: "lease_agreement"})
	})
	res := extractWith(t, m, Options{WindowBytes: 50}, strings.Repeat("linha sem nada pessoal\n", 4), nil)
	if res.Attributes.DocumentType != "lease_agreement" {
		t.Fatalf("document type = %q", res.Attributes.DocumentType)
	}
}

func TestUnreadableAnswerIsRetriedInHalves(t *testing.T) {
	text := "Maria da Silva\nTestemunha: Pedro Souza\n"
	calls := 0
	m := stub(func(window string) (*llm.Response, error) {
		calls++
		if calls == 1 {
			return &llm.Response{Content: []byte(`{"findings":[`), Truncated: true}, nil
		}
		var a answer
		for _, name := range []string{"Maria da Silva", "Pedro Souza"} {
			if strings.Contains(window, name) {
				a.Findings = append(a.Findings, proposal{Category: PersonName, Quote: name})
			}
		}
		return reply(a)
	})
	res := extractWith(t, m, Options{}, text, nil)
	if calls != 3 || res.Unparsed != 0 || len(res.Findings) != 2 || !res.Complete() {
		t.Fatalf("calls = %d, result = %+v", calls, res)
	}
}

func TestAnswerUnreadableAfterRetryIsCountedNotFatal(t *testing.T) {
	m := stub(func(string) (*llm.Response, error) { return &llm.Response{Content: []byte("not json")}, nil })
	res := extractWith(t, m, Options{}, "Maria da Silva\nTestemunha: Pedro Souza\n", nil)
	if res.Unparsed != 2 || res.Complete() {
		t.Fatalf("result = %+v", res)
	}
}

func TestPositionsHoldAcrossWindows(t *testing.T) {
	text := strings.Repeat("linha sem nada pessoal\n", 5) + "Testemunha: Pedro Souza\n"
	var windows []string
	m := stub(func(w string) (*llm.Response, error) {
		windows = append(windows, w)
		if strings.Contains(w, "Pedro Souza") {
			return reply(answer{Findings: finds(PersonName, "Pedro Souza")})
		}
		return reply(answer{})
	})
	res := extractWith(t, m, Options{WindowBytes: 50}, text, nil)
	if len(windows) < 2 || strings.Join(windows, "") != text {
		t.Fatalf("windows must split the text and cover it exactly once: %q", windows)
	}
	if len(res.Findings) != 1 || res.Findings[0].Line != 6 || res.Findings[0].Start != strings.Index("Testemunha: Pedro Souza", "Pedro") {
		t.Fatalf("findings = %+v", res.Findings)
	}
}

func TestMaxWindowsBoundsTheCalls(t *testing.T) {
	calls := 0
	m := stub(func(string) (*llm.Response, error) { calls++; return reply(answer{}) })
	res := extractWith(t, m, Options{WindowBytes: 50, MaxWindows: 2}, strings.Repeat("linha sem nada pessoal\n", 10), nil)
	if calls != 2 || res.Skipped != res.Windows-2 || res.Complete() {
		t.Fatalf("calls = %d, result = %+v", calls, res)
	}
}

func TestModelErrorIsReturnedForRetry(t *testing.T) {
	down := errors.New("model server unreachable")
	_, err := New(stub(func(string) (*llm.Response, error) { return nil, down }), Options{}).
		Extract(context.Background(), contract, nil)
	if !errors.Is(err, down) {
		t.Fatalf("err = %v, want the model error", err)
	}
}

func TestEmptyTextAsksNothing(t *testing.T) {
	m := stub(func(string) (*llm.Response, error) {
		t.Fatal("no call expected for an empty text")
		return nil, nil
	})
	if res := extractWith(t, m, Options{}, "", nil); res.Windows != 0 || !res.Complete() {
		t.Fatalf("result = %+v", res)
	}
}

func TestSpecialCategories(t *testing.T) {
	for _, c := range []string{HealthData, BiometricData, SexLifeOrientation} {
		if !Special(c) {
			t.Errorf("%s must be special", c)
		}
	}
	for _, c := range []string{PersonName, PostalAddress, DateOfBirth, pii.CategoryCPF} {
		if Special(c) {
			t.Errorf("%s must not be special", c)
		}
	}
}
