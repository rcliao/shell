package bridge

// AgentResponse is the typed response from bridge to callers.
// It contains the cleaned text (all directives stripped) plus any
// side-effect outputs collected during response processing.
type AgentResponse struct {
	// Stopped is set when the turn was stopped on request (InterruptTurn).
	// Text is then whatever had been written before the stop.
	Stopped bool

	// Failure is set when the CLI could not run the turn at all: ErrLoginExpired
	// or ErrUsageLimit. Text is then a notice (or empty), not an answer.
	Failure error

	// Text is the cleaned response with all directives stripped.
	Text string

	// Photos collected during response processing (from [generate-image]
	// directives and [artifact type="image"] markers).
	Photos []Photo

	// Videos collected during response processing (from [artifact type="video"]
	// markers, e.g. the generate-video skill).
	Videos []Video

	// Documents collected during response processing (from
	// [artifact type="document"] markers, e.g. a project doc export).
	Documents []DocumentAttachment
}

// Photo represents an image to be sent to the chat.
type Photo struct {
	Data    []byte // image bytes
	Caption string // optional caption
}

// Video represents a video to be sent to the chat.
type Video struct {
	Data    []byte // video bytes (e.g. mp4)
	Caption string // optional caption
}

// DocumentAttachment represents a file to be sent to the chat as a document.
// Path-based, unlike Photo/Video: documents are living files (a project doc,
// an export) sent from where they live, not transient artifacts read into
// memory and archived.
type DocumentAttachment struct {
	Path    string // absolute path to the file
	Caption string // optional caption
}
