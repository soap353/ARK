package fieldguide

import "testing"

func TestLoadGuideAndSearch(t *testing.T) {
	g, err := LoadGuide()
	if err != nil {
		t.Fatalf("LoadGuide failed: %v", err)
	}
	if len(g.Conditions) < 20 {
		t.Errorf("expected at least 20 conditions, got %d", len(g.Conditions))
	}
	if len(g.Remedies) < 20 {
		t.Errorf("expected at least 20 remedies, got %d", len(g.Remedies))
	}

	burns := g.Search("burn", "", "")
	if len(burns) == 0 {
		t.Errorf("expected remedies matching 'burn'")
	}

	coughs := g.Search("", "cough", "Home Remedy")
	if len(coughs) == 0 {
		t.Errorf("expected home remedies for 'cough'")
	}

	packs, err := GetCreatorPacks()
	if err != nil || len(packs) == 0 {
		t.Errorf("expected creator packs to load, got len=%d err=%v", len(packs), err)
	}
}

func TestEveryConditionHasRemediesAndValidData(t *testing.T) {
	g, err := LoadGuide()
	if err != nil {
		t.Fatalf("LoadGuide failed: %v", err)
	}

	validConds := make(map[string]bool, len(g.Conditions))
	for _, c := range g.Conditions {
		validConds[c.Slug] = true
		matches := g.Search("", c.Slug, "")
		if len(matches) == 0 {
			t.Errorf("condition %q (%s) has 0 remedies; every filter must return at least 1 remedy", c.Slug, c.Label)
		}
	}

	seenSlugs := make(map[string]bool, len(g.Remedies))
	for _, r := range g.Remedies {
		if r.Slug == "" || r.Name == "" || r.Uses == "" || r.Cautions == "" || r.SourceUrl == "" {
			t.Errorf("remedy %q is missing required fields (name/uses/cautions/sourceUrl)", r.Slug)
		}
		if seenSlugs[r.Slug] {
			t.Errorf("duplicate remedy slug %q", r.Slug)
		}
		seenSlugs[r.Slug] = true
		for _, cond := range r.Conditions {
			if !validConds[cond] {
				t.Errorf("remedy %q references unknown condition slug %q", r.Slug, cond)
			}
		}
	}
}
