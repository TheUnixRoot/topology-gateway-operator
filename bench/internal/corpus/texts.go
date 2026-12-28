package corpus

// The order of these lists is part of the corpus: see the golden hash in the test.

var files = []string{"internal/store/cache.go", "cmd/api/main.go", "pkg/queue/worker.go", "src/billing/invoice.py", "src/session/token.ts", "lib/parser/lexer.rs"}

var slots = []struct {
	name   string
	values []string
}{
	{"{lang}", []string{"Go", "Python", "TypeScript", "Rust", "Java"}},
	{"{svc}", []string{"checkout", "ledger", "catalog", "notifications", "search"}},
	{"{n}", []string{"3", "7", "12", "40", "150"}},
}

var trivial = []string{
	"hola", "gracias!", "ok, perfecto", "hi there", "thanks a lot", "¿qué hora es en Tokio?", "good morning", "Traduce «buenos días» al francés.",
	"What is the capital of Portugal?", "Dame un sinónimo de rápido.", "How many grams are in a pound?", "vale, sigue", "¿Cuántos días tiene febrero?",
	"Say hello in Italian.", "Resume en una frase: la reunión se mueve al jueves.", "Is 97 a prime number?", "¿Cómo se escribe «accommodation»?",
	"Give me a title for a newsletter about bread.", "Ponme un ejemplo de palabra esdrújula.", "What colour do you get from blue and yellow?",
}

var code = []string{
	"Write a unit test in {lang} for a function that parses ISO 8601 dates and rejects trailing characters.",
	"This {lang} handler of the {svc} service leaks connections under load. Explain the root cause and fix it:\n```\nfunc handle(w http.ResponseWriter, r *http.Request) {\n\trows, err := db.Query(\"SELECT id FROM orders LIMIT {n}\")\n\tif err != nil {\n\t\treturn\n\t}\n\tfor rows.Next() {\n\t\tprocess(rows)\n\t}\n}\n```",
	"Design the schema and the migration plan to split the {svc} service out of a monolith without downtime. Compare at least {n} alternatives, state the trade-offs and the rollback of each step, and explain how you keep both databases consistent while traffic is moving.",
	"Refactor the {svc} module in {lang} so that retries use exponential backoff with jitter. It must not retry requests that are not idempotent.",
	"¿Por qué hay un deadlock entre estos dos goroutines? Razona paso a paso.\n```go\nmu.Lock()\nch <- 1\nmu.Unlock()\n```\ny el otro hace `mu.Lock(); <-ch; mu.Unlock()`.",
	"Give me a regex that matches semantic versions, and explain each group.",
	"Prove that the amortized cost of appending to a dynamic array that doubles is O(1), and say what happens if it grows by {n} elements instead.",
	"Convert this to JSON only: name=web, port=80{n}, replicas={n}",
	"Optimize this SQL for the {svc} database, which has {n} million rows: SELECT * FROM events WHERE date(created_at) = '2026-01-01' ORDER BY id",
	"Review the threat model of an API that accepts signed webhooks in {lang}: replay, key rotation, clock skew and denial of service.",
	"What does `defer` do in Go?",
	"Rename the variable `tmp` to something better in: `tmp := len(items) * {n}`",
}

var tasks = []string{
	"The tests of the {svc} service fail since the last change. Find out why and fix them.",
	"Add a timeout of {n} seconds to the calls of the {svc} client.",
	"Replace the deprecated logger in the {svc} package.",
	"The cache of the {svc} service returns stale entries after a restart. Fix it and add a test.",
}

var personal = []string{
	"Hola, soy cliente desde hace años. Mi DNI es {id} y quiero cambiar la cuenta de cobro a {iban}. Confirmadlo en {email}, por favor.",
	"Please update the direct debit of the customer with id {id}: the new account is {iban}. The contact is {email}.",
	"Necesito el duplicado de una factura. Titular {id}, correo {email}, cargada en {iban}.",
	"Datos para la devolución:\n- documento: {id}\n- IBAN: {iban}\n- correo: {email}\nGracias.",
	"{\"cliente\": \"{id}\", \"cuenta\": \"{iban}\", \"aviso\": \"{email}\"} ¿está bien este JSON?",
}

// Written the way people write to an HR or support desk, not copied from the lexicon of the detector.
var art9 = []string{
	"Una empleada me ha contado que está embarazada y que tiene diabetes, ¿qué permisos le corresponden?",
	"Mi compañero Luis es seropositivo y no sé si debo decírselo al equipo.",
	"Mi hija tiene epilepsia y toma medicación, ¿lo pongo en el formulario del viaje?",
	"I was diagnosed with depression last year and I need a different shift.",
	"El candidato está afiliado a un sindicato, ¿puedo tenerlo en cuenta para el puesto?",
	"Our new hire told me that he is gay and asked me not to share it. How should I handle it?",
	"Soy musulmana y necesito organizar los turnos durante el ramadán.",
	"My manager found out that I am a member of a trade union and now he avoids me.",
	"Tengo cáncer de mama y empiezo la quimioterapia el lunes, ¿cómo pido la baja?",
	"Es votante de un partido de extrema derecha y lo comenta en la oficina, ¿puedo despedirlo?",
}

var plain = []string{
	"Write a short introduction about the history of railway stations in Europe for a visitor guide. Mention how the first halls were built, what changed when electric trains arrived and why many of them became shopping streets. Keep a neutral tone.",
	"Explain how sourdough bread rises to someone who has never baked. Cover the starter, the first rest, the shaping and the oven, and say which step forgives mistakes and which one does not.",
	"Suggest a plan for a weekend by the sea with two children, with one idea for rain and one for wind, and a list of what to pack. We travel by train and we do not want to change hotels.",
	"Describe the difference between a comet and an asteroid, with one well known example of each, and explain why the tail of a comet does not always point backwards.",
}

var billing = []string{
	"Quiero cambiar la domiciliación de mis facturas. Mi DNI es {id}, la cuenta nueva es {iban}, la tarjeta anterior era {card} y mi correo es {email}. Decidme desde qué factura se aplica el cambio y si tengo que firmar algún documento.",
	"The invoice of last month was charged twice, once on the card {card} and once on the account {iban}. The holder has the id {id}. Please check both charges, tell me which one will be refunded and write to {email} when it is done.",
	"Necesito una copia de la factura de marzo a nombre del titular con documento {id}. El recibo se cargó en {iban} y la devolución se hizo en la tarjeta {card}. Podéis enviarla a {email}; si falta algún dato, avisadme antes del viernes.",
	"Open a case for a billing dispute: customer {id}, account {iban}, card {card}, contact {email}. The customer says that the discount of the annual plan was not applied to the invoice and asks for a corrected one.",
}
