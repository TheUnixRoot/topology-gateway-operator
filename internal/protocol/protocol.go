// Package protocol is the contract between the pipeline of the gateway and the APIs of coding agents: the OpenAI Responses API and
// the Anthropic Messages API. The packages below it know the formats and nothing else: they make no calls, and privacy, routing and
// spending are decided by the pipeline, which is the same one for every dialect.
package protocol

import (
	"github.com/TheUnixRoot/topology-gateway-operator/internal/cards"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/guard"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

// Dialect is one API. Implementations hold no state.
type Dialect interface {
	// Name is config.DialectResponses or config.DialectMessages.
	Name() string
	// Endpoint tells the guard which body it reads.
	Endpoint() guard.Endpoint

	// Validate refuses what the gateway cannot serve correctly. It runs before anything else looks at the body.
	Validate(body map[string]any) *oai.Error

	// ChatRequest returns the same request for chat completions. The pipeline reads it to find loops, conversations, the tier and the
	// domain, and sends it to backends that only know that API. body stays as it is; the result may share its strings, but no maps or
	// lists. dropped names, in a stable order, what has no equivalent, such as tools that the provider would run. It never fails: what
	// cannot be read is left out here, and the text of it stays visible to the router where possible.
	ChatRequest(body map[string]any) (chat map[string]any, dropped []string)

	// Compose adds the prompts and the cards of the gateway to a native body, in the places that cards.Compose uses for a chat.
	// Values that change are replaced, never written to, because body may share them.
	Compose(body map[string]any, p cards.Prompt, s cards.Selection)
	// Prepare makes the last changes to a native body before it goes to a backend that speaks the dialect.
	Prepare(body map[string]any)

	// Adapter keeps what an answer needs from its redacted request, so that the request itself can be freed.
	Adapter(body map[string]any) Adapter

	// Usage returns the usage of a native answer in the form of chat completions: prompt_tokens includes the cached ones, which are in
	// prompt_tokens_details.cached_tokens. nil when the answer has none.
	Usage(answer map[string]any) map[string]any
	// Rehydrate puts the original values back into a whole native answer, in place.
	Rehydrate(r *guard.Redactor, answer map[string]any)

	// ErrorBody is the error envelope of the dialect. It keeps the code and the extra fields of the error.
	ErrorBody(e *oai.Error) map[string]any
}

// Adapter turns the answer of a backend into the one the client expects.
type Adapter interface {
	// Answer translates a chat completion that is already rehydrated.
	Answer(chat map[string]any) map[string]any
	// FromChat translates a stream of chat completion chunks that are already rehydrated.
	FromChat() Relay
	// Native relays a stream in the dialect itself and puts the original values back. r is nil when nothing has to be put back.
	Native(r *guard.Redactor) Relay
}

// Restorer is an Adapter of an API whose answers repeat parts of the request. Restore puts those of the client back, still redacted, into
// a whole native answer, where the backend has the prompts and the cards of the gateway. Native does the same for streams.
type Restorer interface {
	Restore(answer map[string]any)
}

// Event is one server-sent event.
type Event struct {
	Name string // the "event:" line
	Data map[string]any
}

// Text is a piece of the answer, for the detector of repetitions.
type Text struct {
	Channel string // pieces of the same text have the same channel
	Text    string
}

// Relay turns the events of a backend into the events of the client. Use one per stream, from one goroutine. Whatever the backend
// does, the client gets a sequence that its SDK accepts: every block that was opened is closed before the last event.
type Relay interface {
	// Push takes the next event of the backend and returns the events to send now, often none or several.
	Push(event map[string]any) []Event
	// Texts of the last Push that a reader sees: the answer and its reasoning, not the arguments of tools.
	Texts() []Text
	// End is called once after the last event of a stream that ended well.
	End() []Event
	// Cut is called instead of End when the gateway stops an answer that repeats itself. The client gets a complete, shorter answer.
	Cut() []Event
	// Fail is called instead of End when the stream broke. The client gets an error event.
	Fail(e *oai.Error) []Event
	// Usage so far, in the form of Dialect.Usage. nil when the backend sent none.
	Usage() map[string]any
}
