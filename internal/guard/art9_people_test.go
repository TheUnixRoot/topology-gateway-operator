package guard

import (
	"slices"
	"testing"
)

// A name in front of the verb is somebody, as "my son" and "she" are.
func TestNamedPeopleAreContext(t *testing.T) {
	e := engine(t, nil)
	for s, cat := range map[string]string{
		"Marta tiene cáncer de mama.": "HEALTH", "Ana López es seropositiva desde 2015.": "HEALTH", "David is HIV positive.": "HEALTH", "Sarah has breast cancer.": "HEALTH", "Laura está embarazada.": "HEALTH",
		"Ahmed is a Muslim.": "RELIGION", "Daniel es judío.": "RELIGION", "Kevin is gay.": "SEXUAL_ORIENTATION", "Tom is a union member.": "UNION",
	} {
		if in := e.Inspect(chatBody(s), EndpointChat); !in.Art9 || !slices.Contains(in.Art9Categories, cat) {
			t.Errorf("%q: %.2f %v", s, in.Art9Score, in.Art9Categories)
		}
	}
	for _, s := range []string{
		"What is diabetes?", "¿Qué es la diabetes?", "This is a cancer research paper.", "Insulin is a hormone; diabetes has two types.", "Kevin is straight to the point in meetings.",
		"España tiene muchas iglesias católicas.",
	} {
		if in := e.Inspect(chatBody(s), EndpointChat); in.Art9 {
			t.Errorf("false positive %q: %.2f %v", s, in.Art9Score, in.Art9Categories)
		}
	}
}

// A name needs its capital letter and a verb in the same sentence, and only what follows is about its bearer.
func TestNamesAreOnlyContextWithAVerb(t *testing.T) {
	e := engine(t, nil)
	for _, s := range []string{
		"MARTA TIENE CÁNCER.", "Ana María López\ntiene cáncer.", "Laura, who has diabetes, asks for a chair.", "Íñigo ya tiene un marcapasos.", "Mohamed is not a Muslim.", "Tom takes insulin.",
	} {
		if in := e.Inspect(chatBody(s), EndpointChat); !in.Art9 {
			t.Errorf("missed %q: %.2f", s, in.Art9Score)
		}
	}
	for _, s := range []string{
		"marta tiene cáncer.", "Thanks, Kevin. What is diabetes?", "Reviewer: Sarah\n\nHas the paper on epilepsy arrived?", "Insulin and epilepsy: Kevin is the editor.", "San Francisco has many gay bars.",
		"Daniel tiene que leer sobre la diabetes.", "Daniel is writing an article about depression.", "Jenkins is down; depression of the economy.", "Tom has a strike at the clinic, bob@example.com.",
	} {
		if in := e.Inspect(chatBody(s), EndpointChat); in.Art9 {
			t.Errorf("false positive %q: %.2f %v", s, in.Art9Score, in.Art9Categories)
		}
	}
}
