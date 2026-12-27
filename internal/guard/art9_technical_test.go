package guard

import "testing"

func checkArt9(t *testing.T, blocked, allowed []string) {
	t.Helper()
	e := engine(t, nil)
	for want, l := range map[bool][]string{true: blocked, false: allowed} {
		for _, s := range l {
			if in := e.Inspect(chatBody(s), EndpointChat); in.Art9 != want {
				t.Errorf("%q: blocked %v, %.2f %v", s, in.Art9, in.Art9Score, in.Art9Categories)
			}
		}
	}
}

// A technical word next to the term does not matter when the sentence is about somebody.
func TestTechnicalWordsDoNotHidePeople(t *testing.T) {
	checkArt9(t, []string{
		"She is a non-binary operator at our plant.", "My colleague is a non-binary content moderator.", "ana@example.org is a non-binary data protection officer.", "My sister is an agnostic language tutor.",
		"My daughter uses the label non-binary.", "The employee has to give a fingerprint for each request.", "The patient identifies as a non-binary data person.", "Sarah is a non-binary operator, sarah@example.org.",
	}, []string{
		"I have non-binary files, ask ana@example.org.", "Bob has a framework-agnostic component.", "Marta is moving the non-binary files.", "The core is agnostic to the storage backend, ask dev@example.com.",
	})
}

// The next column of a table is no context of a term.
func TestTechnicalWordsInTheNextColumn(t *testing.T) {
	checkArt9(t, []string{
		"name,email,religion,team\nAna Lopez,ana@example.org,agnostic,Platform\nOmar Aziz,omar@example.org,agnostic,Design\n",
		"name\temail\tgender\tteam\nAna Lopez\tana@example.org\tnon-binary\tData\n", "Ana Lopez;ana@example.org;Data;non-binary", "ana@example.org|agnostic|Platform", "ana@example.org,agnostic/Platform",
	}, []string{"Skip non-binary files, dev@example.com", "The certificate_fingerprint of the host, dev@example.com"})
}

// Phrases about a person stay blocked however they end; only known technical uses pass.
func TestOpenSelfPhrases(t *testing.T) {
	checkArt9(t, []string{
		"She came out as a transgender woman last year.", "He came out as a homosexual.", "He came out as a woman.", "I lost my job because of my transition.", "My transition is going well; the hormones help.",
		"She is converting to Zoroastrianism.", "Our analyst is converting to Orthodox Judaism.", "The new analyst votes for Le Pen.",
	}, []string{
		"warning: converting to 'int' from 'double'", "Converting to JSON fails with an error.", "Converting to a time.Time is a common operation.", "The result came out as NaN.", "The timestamps come out as null.",
		"My transition does not work in Safari.", "Each follower votes for one candidate leader.",
	})
}

// The technical word in front has to be the subject, not the place where the subject works.
func TestTechnicalWordsInFrontAreTheSubject(t *testing.T) {
	checkArt9(t, []string{
		"My colleague at the next table is a member of the union.", "The nurse in the field joined the union.", "Mi compañera de la web está de baja.", "La empleada del servidor está de baja.", "El empleado está de baja en la web.",
	}, []string{
		"The type of the field is a member of the union.", "Each value in the table belongs to the union.", "I am not sure whether the value belongs to a union in C.", "El nodo del cluster está de baja.", "Javier está de baja en la lista de correo.",
	})
}

func TestCompoundsAboutPeople(t *testing.T) {
	checkArt9(t, []string{
		"My father is an ex-agnostic.", "She is a semi-agnostic, he said.", "Mi padre es ex-agnóstico.", "Ana Lopez, ana@example.org, ex-agnostic",
	}, []string{"I have a framework-agnostic component.", "A design-system-agnostic method, noreply@example.com"})
}

// The label in front says what the word is, whatever follows.
func TestLabelsInFrontOfAMailbox(t *testing.T) {
	checkArt9(t, []string{
		"Religion: Christian Ana Weber <ana@example.org>", "Enfermedad: Parkinson Ana López <ana@example.org>", "Orientation: Gay Ana Weber <ana@example.org>",
	}, []string{
		"Author: Christian Weber <cw@example.org>", "Co-Authored-By: Hans Christian Weber <cw@example.org>", "Maintainer: Christian Weber <cw@example.org>", "Christian Weber <cw@example.org>",
	})
}
