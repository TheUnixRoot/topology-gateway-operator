package guard

import (
	"testing"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
)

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
		"I have non-binary files, ask ana@example.org.", "Bob has a framework-agnostic component.", "Marta is moving the non-binary files.",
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

// A technical word in front of the phrase is often only the place where somebody works.
func TestTechnicalWordsInFrontOfAPhrase(t *testing.T) {
	checkArt9(t, []string{
		"My colleague at the next table is a member of the union.", "The nurse in the field joined the union.", "Mi compañera de la web está de baja.", "La empleada del servidor está de baja.", "El empleado está de baja en la web.",
	}, []string{
		"Each value in the table belongs to the union.", "I am not sure whether the value belongs to a union in C.", "Javier está de baja en la lista de correo.",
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
		"Author: Christian Weber <cw@example.org>", "Co-Authored-By: Hans Christian Weber <cw@example.org>", "Maintainer: Christian Weber <cw@example.org>", "> To: Bob <bob@example.org>, Christian Weber <cw@example.org>",
	})
}

// Every one of these passed a set of rules about the words near a term. v0.1 refused them all, and only whole phrases of a closed list
// pass today.
func TestOnlyWholePhrasesAreTechnical(t *testing.T) {
	checkArt9(t, []string{
		"El técnico web está de baja por ansiedad.", "La persona que lleva la web está de baja.", "The nurse who shares my table joined the union.", "Sally Field joined the union.", "She joined the union set up last year.",
		"The girl who joined the union shares my desk.", "Employee 1 came out as gay.", "The woman who wrote the text came out as lesbian.", "The nurse is converting to Latin Catholicism.", "Our broker votes for Le Pen.",
		"Since my transition Chrome still fills in my old name.", "Religion: agnostic Language: English Contact: ana@example.org", "Ana Lopez agnostic Platform ana@example.org", "Ana Lopez, ana@example.org, openly-agnostic",
		"Our non-binary data protection officer: sam@example.org", "Siobhan Kelly, non-binary data journalist, siobhan@example.org", "The form rejects the value 'non-binary' for siobhan@example.org.", "I have a non-binary label in my HR profile.",
		"Ana López, 12345678Z, fingerprint(s) enrolled", "Attached: fingerprint.jpg of Ana López, 12345678Z", "The police asked for the fingerprint file of Siobhan Kelly, siobhan@example.org.", "siobhan@example.org is on two IVF lists.",
		`employee.fingerprint = "Rk1SACAyMAAAAADw"  # siobhan@example.org, left thumb`, "The Baptist Ana Weber <ana@example.org> wrote to us.", "Siobhan Kelly, Parkinson <siobhan@example.org>", "Diagnosis Parkinson Ana López <ana@example.org>",
		"From: Ana <ana@example.org>. Religion: Christian Ana Weber <ana@example.org>", "To: the parish\nBaptist Ana Weber <ana@example.org>",
		// a phrase of the list does not excuse the rest of the text
		"I have non-binary files, and my sister is non-binary.", "Converting to JSON fails. I am converting to Islam.", "The library is framework-agnostic. ana@example.org is agnostic.", "converting to\nint", "ana@example.org,non-binary,files",
	}, []string{
		"The library is platform\u2011agnostic, ask dev@example.com.", "Converting to `string` fails.", "Skip non-binary files, dev@example.com", "The cert.fingerprint of the host, dev@example.com",
	})
	e := engine(t, func(p *config.Policy) {
		p.Art9.ExtraRules = []config.Art9Rule{{Term: "converting to pdf", Category: "HEALTH", Weight: 1}}
	})
	if in := e.Inspect(chatBody("converting to pdf"), EndpointChat); !in.Art9 {
		t.Error("the list overrules a rule of the user")
	}
}
