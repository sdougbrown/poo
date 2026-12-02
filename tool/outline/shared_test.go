package outline

import "testing"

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
