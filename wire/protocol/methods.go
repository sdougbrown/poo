package protocol

import "encoding/json"

// The method table: the catalog of the methods the wire serves, with
// the params and result types each one exchanges.
//
// The dispatch reads its own decode calls, and this table is the one
// catalog the published JSON Schema is generated from: a method the
// table does not name has no schema, and a shape the table names that
// the recorded traffic does not speak fails the test that validates
// the traffic against the schema. A method that changes shape changes
// its entry here and regenerates the schema in the same change.

// MethodShape is what one method exchanges.
type MethodShape struct {
	// Params is the zero value of the params type. A nil Params means
	// the method takes no params object.
	Params any
	// Result is the zero value of the result type. A nil Result means
	// the method answers with the empty object, and a map[string]any
	// Result means it answers with a free-form object.
	Result any
	// Notification marks a method the server sends as a notification:
	// it carries params, no id, and answers nothing.
	Notification bool
	// ServerAsk marks a method the server calls: the request travels
	// from the server to the client, and the client's answer is the
	// result.
	ServerAsk bool
	// View marks a method of the view surface, which the server gates
	// on the negotiated view before it serves it.
	View bool
}

// Methods is the method table, by the method's name.
//
// The client-callable methods, the server's asks, and the server's
// notifications are all here, so a client reads the whole call surface
// from one place.
var Methods = map[string]MethodShape{
	MethodInitialize:              {Params: InitializeParams{}, Result: InitializeResult{}},
	MethodSessionCreate:           {Params: CreateParams{}, Result: SessionInfo{}},
	MethodSessionLoad:             {Params: LoadParams{}, Result: SessionInfo{}},
	MethodSessionResumeRun:        {Params: ResumeRunParams{}, Result: ResumeRunResult{}},
	MethodSessionFork:             {Params: ForkParams{}, Result: SessionInfo{}},
	MethodSessionList:             {Params: ListParams{}, Result: ListResult{}},
	MethodSessionEventAttachments: {Params: EventAttachmentsParams{}, Result: EventAttachmentsResult{}},
	MethodSessionSubmission:       {Params: SubmissionParams{}, Result: SubmissionResult{}},
	MethodSessionToolInput:        {Params: ToolInputParams{}, Result: ToolInputResult{}},
	MethodSessionFeedInput:        {Params: FeedInputParams{}, Result: FeedInputResult{}},
	MethodSessionGet:              {Params: GetParams{}, Result: GetResult{}},
	MethodSessionRename:           {Params: RenameParams{}},
	MethodSessionConfigure:        {Params: ConfigureParams{}, Result: ConfigureResult{}},
	MethodSessionCompact:          {Params: CompactParams{}, Result: CompactResult{}},
	MethodSessionFocus:            {Params: FocusParams{}, Result: FocusResult{}},
	MethodSessionClose:            {Params: CloseParams{}},
	MethodSessionAttach:           {Params: AttachParams{}, Result: AttachResult{}},
	MethodSessionDetach:           {Params: DetachParams{}},
	MethodSessionHistory:          {Params: HistoryParams{}, Result: HistoryResult{}},
	MethodSessionLiveState:        {Params: LiveStateParams{}, Result: LiveStateResult{}},
	MethodSessionLiveStateChanged: {Params: LiveStateChangedParams{}, Notification: true},
	MethodModelsList:              {Params: ModelsParams{}, Result: ModelsResult{}},
	MethodModelsChanged:           {Params: ModelsChangedParams{}, Notification: true},
	MethodRunPrompt:               {Params: PromptParams{}, Result: PromptResult{}},
	MethodRunMessage:              {Params: MessageParams{}, Result: MessageResult{}},
	MethodRunInspect:              {Params: InspectParams{}, Result: InspectResult{}},
	MethodRunCancel:               {Params: CancelParams{}},
	MethodRunBackground:           {Params: BackgroundParams{}, Result: BackgroundResult{}},
	MethodJobCancel:               {Params: JobCancelParams{}},
	MethodSettingsGet:             {Params: SettingsParams{}, Result: map[string]any{}},
	MethodPermissionAsk:           {Params: AskParams{}, Result: AskResult{}, ServerAsk: true},
	MethodPermissionResolved:      {Params: ResolvedParams{}, Notification: true},
	MethodViewOpen:                {Params: ViewOpenParams{}, Result: ViewSnapshot{}, View: true},
	MethodViewResize:              {Params: ViewResizeParams{}, Result: ViewResizeResult{}, View: true},
	MethodViewIntent:              {Params: ViewIntentParams{}, Result: json.RawMessage{}, View: true},
	MethodViewForm:                {Params: FormParams{}, Result: FormSnapshot{}, View: true},
	MethodViewFormSubmit:          {Params: FormSubmitParams{}, Result: json.RawMessage{}, View: true},
	MethodViewClose:               {Params: ViewCloseParams{}, View: true},
	MethodViewUpdate:              {Params: ViewUpdate{}, Notification: true, View: true},
	MethodEvent:                   {Params: Event{}, Notification: true},
}
