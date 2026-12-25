package vsr

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/cards/match"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

const (
	// sampleBytes caps the text the lexicons read: half from the start and half from the end, where requests are stated.
	sampleBytes = 8 << 10
	// shortTurn is the length, in characters, under which a turn without technical content is taken as small talk or plumbing.
	shortTurn = 80
)

// Classes of the lexicon.
const (
	clsDeep = iota
	clsReask
	clsConstraint
	clsTechnical
	clsFormat
	clsDesign
	clsDebug
	clsChitchat
	classes
)

// Generic English and Spanish vocabulary; ";" separates phrases. Domain vocabulary belongs to the Domain resources.
var lexicon = newSet(map[int]string{
	clsDeep: `architecture; architectural; refactor; refactors; refactored; refactoring; audit; auditing; contradiction; contradictions; optimize;
		optimise; optimizing; optimization; optimisation; prove; proof; theorem; derive; derivation; deadlock; deadlocks; race condition; race conditions;
		migrate; migration; migrations; vulnerability; vulnerabilities; threat model; trade-off; trade-offs; tradeoff; tradeoffs; root cause; why;
		compare; comparison; reason about; step by step; what happens if; what happens when; what would happen; how does it affect; what effect; what mechanism;
		implications; backpressure; back pressure; concurrency; scalability; bottleneck; invariant; invariants; quantization; hessian; jacobian; steganography;
		consensus; eventual consistency; time complexity; equivalent to; conclude; without using; do not use; don't use; clichés;
		arquitectura; arquitecturas; refactoriza; refactorizar; refactorización; auditoría; auditar; contradicción; contradicciones; optimiza; optimizar;
		optimización; demuestra; demostrar; demostración; teorema; condición de carrera; condiciones de carrera; migrar; migración; migraciones; vulnerabilidad;
		vulnerabilidades; modelo de amenazas; causa raíz; por qué; razona; razonar; razonamiento; compara; comparar; comparación; paso a paso;
		redistribuye; redistribución; cómo varía; qué ocurre; qué pasa si; qué pasa cuando; qué pasaría; qué efecto; qué mecanismo; concluir; equivale;
		contrapresión; concurrencia; escalabilidad; cuello de botella; invariante; cuantización; hessiana; jacobiana; esteganografía; complejidad temporal;
		sin usar; no uses; no use; clichés`,
	clsReask: `that's wrong; that is wrong; this is wrong; that's incorrect; that is incorrect; that's not correct; that is not correct; that's not right;
		that is not right; it's wrong; is incorrect; you're wrong; you are wrong; you were wrong; you made a mistake; you got it wrong; there is an error in your;
		there's an error in your; your answer is wrong; your code fails; doesn't work; does not work; didn't work; did not work; not working; still fails;
		still failing; still broken; still not; still doesn't; same error; doesn't compile; does not compile; won't compile; fix it; correct it; try again;
		check your answer; review your answer;
		eso está mal; está mal; no funciona; sigue sin funcionar; te has equivocado; te equivocas; te equivocaste; corrígelo; corrige; corrígela;
		revisa lo que has dicho; revisa tu respuesta; hay un error en tu respuesta; eso es incorrecto; es incorrecto; no compila; sigue dando error;
		sigue fallando; sigue igual; el mismo error; no es correcto; eso falló; esto falló; eso me falló; esto me falló; tu código falló; tu respuesta falló;
		tu solución falló; vuelve a intentarlo; inténtalo de nuevo`,
	clsConstraint: `without using; do not use; don't use; must; must not; must be; exactly; at most; at least; no more than; no less than; maximum of; minimum of;
		only if; mandatory; required; exclusively; restricted to; do not include; don't include; under no circumstances; strictly;
		sin usar; no uses; no use; exactamente; máximo; mínimo; como máximo; como mínimo; al menos; obligatorio; obligatoria; condición; solo si; debe ser;
		deben ser; no incluyas; no incluya; exclusivamente; restringido a; estrictamente`,
	clsTechnical: `async; await; goroutine; goroutines; mutex; semaphore; websocket; websockets; sse; grpc; graphql; kubernetes; kubectl; docker; terraform; regex;
		stack trace; traceback; segfault; api; endpoint; endpoints; http; json schema; sql; insert into; create table; alter table; select count; typescript;
		javascript; python; golang; rust; c++; java; compiler; middleware; microservice; microservices; mutexes; thread pool; garbage collector; unit test;
		unit tests; ci pipeline; git rebase; dockerfile; yaml; npm; stdout; stderr; equation; equations; derivative; eigenvalue; matrix multiplication;
		ecuación; ecuaciones; derivada; matriz; compilador; microservicio; microservicios; servicio web; prueba unitaria; pruebas unitarias; consulta sql`,
	clsFormat: `as json; in json; valid json; json only; only json; as csv; to csv; as a table; markdown table; as yaml; to yaml; in this format; reformat; convert this;
		return only; reply only; answer only; translate; translate this; summarize; summarise;
		en json; como json; solo json; formato json; en csv; como csv; en una tabla; como tabla; una tabla; en formato; con formato; formatea; convierte;
		devuelve solo; responde solo; traduce; resume el; resume la; resume este; resume esta; resúmeme`,
	clsDesign: `design; architect; architecture; refactor; plan the; plan a; make a plan; implement; build a; build an; create a; create an; develop; evaluate the; propose; write a design;
		diseña; diseño; diseñar; arquitectura; refactoriza; planifica; crea un; crea una; construye; implementa; desarrolla; evalúa la; evalúa el; propón`,
	clsDebug: `error; errors; bug; bugs; fail; fails; failed; failing; failure; crash; crashes; crashed; exception; deadlock; debug; debugging; troubleshoot; diagnose;
		doesn't work; does not work; not working; broken;
		errores; fallo; fallos; falla; fallan; fallando; excepción; depura; depurar; diagnostica; diagnóstico; no funciona; síntoma; síntomas; se cuelga`,
	clsChitchat: `hi; hello; hey; ok; okay; thanks; thank you; good morning; good afternoon; good evening; bye; great; perfect; sure; got it; sounds good;
		hola; vale; gracias; muchas gracias; de acuerdo; buenos días; buenas; buenas tardes; buenas noches; adiós; perfecto; genial; entendido; recibido`,
})

func newSet(phrases map[int]string) *match.Set {
	s := &match.Set{}
	for id, l := range phrases {
		for p := range strings.SplitSeq(l, ";") {
			s.Add(id, p)
		}
	}
	return s
}

// signals of the text of the last user turn.
type signals struct {
	runes     int
	words     int
	counts    [classes]int
	greeting  bool // opens with small talk
	technical bool
}

func (s *signals) has(class int) bool { return s.counts[class] > 0 }

func readSignals(text string) signals {
	s := signals{runes: utf8.RuneCountInString(text)}
	raw := sample(text)
	folded := match.Fold(raw)
	s.words = strings.Count(folded, " ") + 1
	first := strings.IndexFunc(folded, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) // "¡hola!"
	lexicon.Scan(folded, func(class, pos int) {
		s.counts[class]++
		s.greeting = s.greeting || (class == clsChitchat && pos == first)
	})
	s.technical = s.has(clsTechnical) || hasCode(raw) || hasQuantities(folded)
	return s
}

// intent is the dominant class of the turn, or -1 for a plain question.
func (s *signals) intent() int {
	switch {
	case s.has(clsFormat):
		return clsFormat
	case s.has(clsDesign):
		return clsDesign
	case s.has(clsDebug):
		return clsDebug
	case s.greeting && s.runes < shortTurn:
		return clsChitchat
	}
	return -1
}

// constraintDensity is the number of constraints per 50 words.
func (s *signals) constraintDensity() float64 {
	return float64(s.counts[clsConstraint]) / (float64(s.words)/50 + 1)
}

// hasCode finds fenced blocks, inline code and a few constructs that prose does not have.
func hasCode(s string) bool {
	if strings.Count(s, "```") >= 2 {
		return true
	}
	for _, c := range []string{"=>", "();", ");\n", "{\"", "</", "#include", "::", "&&", "!=", "==", "func ", "def ", "SELECT "} {
		if strings.Contains(s, c) {
			return true
		}
	}
	for { // `identifier`
		_, rest, ok := strings.Cut(s, "`")
		if !ok {
			return false
		}
		if end := strings.IndexAny(rest, "` \t\r\n"); end >= 2 && rest[end] == '`' {
			return true
		}
		s = rest
	}
}

// hasQuantities finds amounts of money, percentages and mathematical notation.
func hasQuantities(folded string) bool {
	if strings.Contains(folded, "o(n") || strings.Contains(folded, "o(log") {
		return true
	}
	isDigit := func(b byte) bool { return b >= '0' && b <= '9' }
	for i, r := range folded {
		switch r {
		case '∫', '∑', '√', '∂', '∇', '≤', '≥', '≠', '≈', '∀', '∃':
			return true
		case '%', '$', '€', '£':
		default:
			continue
		}
		before, after := strings.TrimRight(folded[:i], " "), strings.TrimLeft(folded[i+utf8.RuneLen(r):], " ")
		if (before != "" && isDigit(before[len(before)-1])) || (r != '%' && after != "" && isDigit(after[0])) {
			return true
		}
	}
	return false
}

// userTexts returns the newest user text and whether there was an earlier one.
func userTexts(msgs []map[string]any) (last string, followUp bool) {
	for i := len(msgs) - 1; i >= 0; i-- {
		if oai.Role(msgs[i]) != "user" {
			continue
		}
		t := clean(oai.Text(msgs[i]["content"]))
		switch {
		case t == "":
		case last == "":
			last = t
		default:
			return last, true
		}
	}
	return last, false
}

// clean removes what agents and clients wrap around the words of the user.
func clean(s string) string {
	for _, w := range [][2]string{{"<environment_details>", "</environment_details>"}, {"<system-reminder>", "</system-reminder>"}, {"<!--", "-->"}} {
		s = removeBlocks(s, w[0], w[1])
	}
	return strings.TrimSpace(s)
}

func removeBlocks(s, open, closing string) string {
	if !strings.Contains(s, open) {
		return s
	}
	var b strings.Builder
	for {
		i := strings.Index(s, open)
		if i < 0 {
			break
		}
		n := strings.Index(s[i+len(open):], closing)
		if n < 0 {
			break
		}
		b.WriteString(s[:i])
		s = s[i+len(open)+n+len(closing):]
	}
	b.WriteString(s)
	return b.String()
}

func sample(s string) string {
	if len(s) <= sampleBytes {
		return s
	}
	return head(s, sampleBytes/2) + "\n" + tail(s, sampleBytes/2)
}

func head(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func tail(s string, n int) string {
	i := len(s) - n
	if i <= 0 {
		return s
	}
	for i < len(s) && !utf8.RuneStart(s[i]) {
		i++
	}
	return s[i:]
}
