package outline

import (
	"strings"
	"testing"
)

func TestAnalyzedReportsMatchBudgetExhaustion(t *testing.T) {
	grammar, err := LoadGrammar(".py")
	if err != nil {
		t.Fatal(err)
	}
	a, err := Analyze(t.Context(), grammar, []byte(strings.Repeat("def f(): pass\n", 32)))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	a.Cursor.SetMatchWorkBudget(1)
	for _, more := a.Cursor.NextMatch(); more; _, more = a.Cursor.NextMatch() {
	}
	if !a.Cursor.DidExceedMatchLimit() {
		t.Fatal("fixture did not exhaust the work budget")
	}
	if !a.Partial() {
		t.Fatal("analysis reported a truncated result as complete")
	}
}

func TestGrammarTablesAgree(t *testing.T) {
	for ext := range DeclarationQueries {
		if _, ok := languages[ext]; !ok {
			t.Errorf("DeclarationQueries holds %s but languages does not; LoadGrammar would nil-load", ext)
		}
	}
	for ext := range languages {
		if _, ok := DeclarationQueries[ext]; !ok {
			t.Errorf("languages holds %s but DeclarationQueries does not; the query would never load", ext)
		}
	}
}
