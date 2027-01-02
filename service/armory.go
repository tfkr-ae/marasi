package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	armorymanager "github.com/tfkr-ae/marasi/armory"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/stream"
)

type armoryTemplate struct {
	ID          uuid.UUID      `json:"id"`
	Name        string         `json:"name"`
	Description string         `json:"description"`
	RawTemplate string         `json:"raw_template"`
	Framing     stream.Framing `json:"framing,omitempty"`
}

type armoryTemplateSummary struct {
	ID          uuid.UUID      `json:"id"`
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Framing     stream.Framing `json:"framing,omitempty"`
}

type armoryTemplateList struct {
	Items []armoryTemplateSummary `json:"items"`
}

type armoryID struct {
	ID uuid.UUID `json:"id"`
}

type armoryTemplateMutation struct {
	Name        *string         `json:"name"`
	Description *string         `json:"description"`
	RawTemplate *string         `json:"raw_template"`
	Framing     *stream.Framing `json:"framing"`
}

type armoryRun struct {
	ID               uuid.UUID               `json:"id"`
	TemplateID       uuid.UUID               `json:"template_id"`
	TemplateSnapshot string                  `json:"template_snapshot"`
	TemplateFraming  stream.Framing          `json:"template_framing,omitempty"`
	UseHTTPS         bool                    `json:"use_https"`
	Wordlists        []string                `json:"wordlists"`
	Status           domain.ArmoryRunStatus  `json:"status"`
	AttackType       domain.ArmoryAttackType `json:"attack_type"`
	MaxConcurrent    int                     `json:"max_concurrent"`
	CreatedAt        time.Time               `json:"created_at"`
	StartedAt        *time.Time              `json:"started_at"`
	FinishedAt       *time.Time              `json:"finished_at"`
	Progress         armoryRunProgress       `json:"progress"`
}

// armoryRunProgress counts what a run has done: the requests it sent and
// stored as entries, and the failed attempts it recorded instead of sending.
type armoryRunProgress struct {
	Entries        int `json:"entries"`
	FailedAttempts int `json:"failed_attempts"`
}

type armoryPayload struct {
	Position int    `json:"position"`
	Value    string `json:"value"`
}

type armoryFailedAttempt struct {
	ID        uuid.UUID       `json:"id"`
	RunID     uuid.UUID       `json:"run_id"`
	Payloads  []armoryPayload `json:"payloads"`
	Error     string          `json:"error"`
	CreatedAt time.Time       `json:"created_at"`
}

type armoryFailedAttemptList struct {
	Items []armoryFailedAttempt `json:"items"`
}

type armoryRunList struct {
	Items []armoryRun `json:"items"`
}

// armoryRunValidation is the POST /armory/run/validate response body for a
// valid run. An invalid one is refused.
type armoryRunValidation struct {
	Status string         `json:"status"`
	Scope  armoryRunScope `json:"scope"`
}

// armoryRunScope says which URLs a run requests are out of scope. It is a
// warning: scope never holds a run back.
type armoryRunScope struct {
	ScopeEnabled bool `json:"scope_enabled"`
	// Complete is false when some URLs were not checked, and
	// IncompleteReason then says why.
	Complete         bool                  `json:"complete"`
	IncompleteReason marasi.ArmoryScopeGap `json:"incomplete_reason,omitempty"`
	CheckedURLs      int                   `json:"checked_urls"`
	OutOfScope       armoryOutOfScope      `json:"out_of_scope"`
}

type armoryOutOfScope struct {
	Count    int                   `json:"count"`
	Examples []armoryOutOfScopeURL `json:"examples"`
}

// armoryOutOfScopeURL is an out-of-scope URL without its query string. Rule
// is null when the default policy decided.
type armoryOutOfScopeURL struct {
	URL  string         `json:"url"`
	Rule *scopeRuleBody `json:"rule"`
}

type armoryRunMutation struct {
	TemplateID    *uuid.UUID
	RawTemplate   *string
	Framing       stream.Framing
	AttackType    domain.ArmoryAttackType
	Wordlists     []string
	UseHTTPS      bool
	MaxConcurrent int
}

var errInvalidArmoryRequest = errors.New("invalid armory request")

var _ = typeSchema[domain.ArmoryRunStatus](&jsonschema.Schema{Type: "string", Enum: []any{
	string(domain.ArmoryRunDraft), string(domain.ArmoryRunInProgress), string(domain.ArmoryRunPaused),
	string(domain.ArmoryRunCompleted), string(domain.ArmoryRunFailed), string(domain.ArmoryRunCancelled),
}})

var _ = typeSchema[marasi.ArmoryScopeGap](enumSchema(
	marasi.ArmoryScopeRequestLimit, marasi.ArmoryScopeTimeLimit, marasi.ArmoryScopeWordlistError, marasi.ArmoryScopeTemplateError,
))

var _ = typeSchema[domain.ArmoryAttackType](&jsonschema.Schema{Type: "string", Enum: []any{
	string(domain.ArmoryAttackHarpoon), string(domain.ArmoryAttackBroadside),
	string(domain.ArmoryAttackTandem), string(domain.ArmoryAttackMaelstrom),
}})

// armoryListInput is the input of a tool that lists project records whole.
type armoryListInput struct {
	optionalProjectToken
}

var _ = declareTool(routeTool[armoryListInput, armoryTemplateList](toolSpec{
	name:        "armory_template_list",
	route:       "GET /armory/template",
	effect:      toolReads,
	description: `List the project's Armory templates, the raw requests with payload positions that fuzzing and brute-force runs are built from. Raw requests are left out; read one with armory_template_get.`,
}))

// armoryTemplateCreateInput is the body of POST /armory/template.
type armoryTemplateCreateInput struct {
	Name        string `json:"name" jsonschema:"template name, not blank"`
	Description string `json:"description,omitempty" jsonschema:"what the template is for"`
	RawTemplate string `json:"raw_template,omitempty" jsonschema:"the whole raw HTTP request as plain text, not base64, with CRLF line endings and a blank line after the headers, and each value to fuzz wrapped in @@"`
	Framing     string `json:"framing,omitempty" enum:"grpc,grpc-web,connect" jsonschema:"message framing, for a template whose body is a message-form body; leave out for any other request"`
	requiredProjectToken
}

var _ = declareTool(routeTool[armoryTemplateCreateInput, armoryTemplate](toolSpec{
	name:   "armory_template_create",
	route:  "POST /armory/template",
	effect: toolChanges,
	description: `Create an Armory template, to fuzz or brute-force a request you write yourself. To start from a captured request, use armory_template_create_from_pair, which escapes it for you. ` +
		"A payload position is a fallback value in markers, such as id=@@1@@, optionally with functions applied in order, such as @@x@@.urlencode(): upper, lower, reverse, trim, base64, hex, sha256, urlencode, pathescape and raw.\n" +
		"The template is a Go template, so elsewhere write \\ as \\\\, @ as \\@ and {{ as {{`{{`}}.\n" +
		"A request line ending in HTTP/2 is sent over HTTP/2.\n" +
		"With framing, the body is each message under its own line, --- message --- for protoscope text or --- message named --- for the protobuf named form, and the content type must name the framing. " +
		`Creating a template sends nothing; next check it with armory_run_validate.`,
}))

// armoryTemplateFromPairInput is the path and body of
// POST /armory/template/from-pair/{id}.
type armoryTemplateFromPairInput struct {
	ID   uuid.UUID `json:"id" jsonschema:"id of the captured pair, from traffic_list"`
	Form string    `json:"form,omitempty" enum:"named,protoscope" jsonschema:"form of each protobuf message of a gRPC, gRPC-Web or Connect call: named (default) uses field names where a schema matches the method, protoscope is for byte-level fuzzing"`
	requiredProjectToken
}

var _ = declareTool(routeTool[armoryTemplateFromPairInput, armoryTemplate](toolSpec{
	name:   "armory_template_create_from_pair",
	route:  "POST /armory/template/from-pair/{id}",
	effect: toolChanges,
	description: `Create an Armory template from a captured request, the easiest way to start fuzzing it. The template is named METHOD host path, and its text is already escaped. ` +
		`It has no payload positions yet, and a run needs at least one: wrap each value to fuzz in raw_template in @@, such as id=@@1@@, and save it with armory_template_update. ` +
		`A gRPC, gRPC-Web or Connect call becomes a body of editable messages with its framing set. A call whose request is still open is refused with stream_request_open.`,
}))

// armoryTemplateGetInput is the path of GET /armory/template/{id}.
type armoryTemplateGetInput struct {
	ID uuid.UUID `json:"id" jsonschema:"id of the template, from armory_template_list"`
	optionalProjectToken
}

var _ = declareTool(routeTool[armoryTemplateGetInput, armoryTemplate](toolSpec{
	name:        "armory_template_get",
	route:       "GET /armory/template/{id}",
	effect:      toolReads,
	description: `Read one Armory template with its raw request. raw_template is plain text, not base64, with each payload position in @@ markers; edit it and save it with armory_template_update.`,
}))

// armoryTemplateUpdateInput is the path and body of
// POST /armory/template/{id}.
type armoryTemplateUpdateInput struct {
	ID          uuid.UUID `json:"id" jsonschema:"id of the template, from armory_template_list"`
	Name        string    `json:"name,omitempty" jsonschema:"new name, not blank"`
	Description string    `json:"description,omitempty" jsonschema:"new description"`
	RawTemplate string    `json:"raw_template,omitempty" jsonschema:"the whole new raw request as plain text, which replaces the old one; armory_template_create describes its syntax"`
	Framing     string    `json:"framing,omitempty" enum:"grpc,grpc-web,connect," jsonschema:"new message framing; an empty string removes it"`
	requiredProjectToken
}

var _ = declareTool(routeTool[armoryTemplateUpdateInput, armoryTemplate](toolSpec{
	name:   "armory_template_update",
	route:  "POST /armory/template/{id}",
	effect: toolDestroys,
	description: `Edit an Armory template, for example to mark payload positions in a request taken from a pair. Fields you leave out keep their value, and the old text of the ones you send is lost. ` +
		`Runs that already exist keep the text the template had when they were created, so create a new run to use the change.`,
}))

// armoryTemplateDeleteInput is the path of DELETE /armory/template/{id}.
type armoryTemplateDeleteInput struct {
	ID uuid.UUID `json:"id" jsonschema:"id of the template, from armory_template_list"`
	requiredProjectToken
}

var _ = declareTool(routeTool[armoryTemplateDeleteInput, armoryID](toolSpec{
	name:   "armory_template_delete",
	route:  "DELETE /armory/template/{id}",
	effect: toolDestroys,
	description: `Delete an Armory template and every run made from it, with their failed attempts. The requests those runs sent stay in the project's traffic. ` +
		`Refused with template_has_active_run while one of its runs is in progress or paused.`,
}))

// armoryTemplateRunListInput is the path of GET /armory/template/{id}/run.
type armoryTemplateRunListInput struct {
	ID uuid.UUID `json:"id" jsonschema:"id of the template, from armory_template_list"`
	optionalProjectToken
}

var _ = declareTool(routeTool[armoryTemplateRunListInput, armoryRunList](toolSpec{
	name:        "armory_template_run_list",
	route:       "GET /armory/template/{id}/run",
	effect:      toolReads,
	description: `List the Armory runs made from one template, with their status and progress. For the runs of every template, or only those with a given status, use armory_run_list.`,
}))

// armoryRunListInput is the query of GET /armory/run.
type armoryRunListInput struct {
	Status []domain.ArmoryRunStatus `json:"status,omitempty" jsonschema:"only runs with one of these statuses; leave out for all"`
	optionalProjectToken
}

var _ = declareTool(routeTool[armoryRunListInput, armoryRunList](toolSpec{
	name:   "armory_run_list",
	route:  "GET /armory/run",
	effect: toolReads,
	description: `List the project's Armory runs, oldest first, with their status and progress. ` +
		`status ["in_progress", "paused"] finds the fuzzing or brute-force attacks that are still active.`,
}))

// armoryRunCreateInput is the body of POST /armory/run.
type armoryRunCreateInput struct {
	TemplateID uuid.UUID `json:"template_id" jsonschema:"id of the template, from armory_template_list"`
	armoryRunSettings
	requiredProjectToken
}

// armoryRunSettings are the body fields that creating and validating a run
// share.
type armoryRunSettings struct {
	AttackType    domain.ArmoryAttackType `json:"attack_type" jsonschema:"harpoon: one position at a time while the others keep their fallback, with one shared wordlist or one per position; broadside: one wordlist, the same payload in every position; tandem: one wordlist per position, read in step until the shortest ends; maelstrom: one wordlist per position, every combination"`
	Wordlists     []string                `json:"wordlists" jsonschema:"non-empty names from wordlist_list: one shared wordlist or one per payload position in order for harpoon, exactly one for broadside, one per payload position in order for tandem and maelstrom"`
	UseHTTPS      *bool                   `json:"use_https,omitempty" jsonschema:"false sends over plain HTTP; default true"`
	MaxConcurrent int                     `json:"max_concurrent,omitempty" jsonschema:"requests in flight at once, 1 to 100; default 10"`
}

var _ = declareTool(routeTool[armoryRunCreateInput, armoryRun](toolSpec{
	name:   "armory_run_create",
	route:  "POST /armory/run",
	effect: toolChanges,
	description: `Create an Armory run, a fuzzing or brute-force attack that puts wordlist payloads into a template's positions. It is a draft and sends nothing until armory_run_start. ` +
		`The run keeps a copy of the template as it is now. ` +
		`use_https is true unless you say otherwise, whatever the captured request used, so send false for an http:// target. ` +
		`A wordlist that does not exist is not noticed here: the run fails when it starts.`,
}))

// armoryRunValidateInput is the body of POST /armory/run/validate.
type armoryRunValidateInput struct {
	RawTemplate string `json:"raw_template" jsonschema:"the raw template text to check, such as raw_template from armory_template_get"`
	Framing     string `json:"framing,omitempty" enum:"grpc,grpc-web,connect," jsonschema:"the template's message framing, if it has one"`
	armoryRunSettings
	optionalProjectToken
}

var _ = declareTool(routeTool[armoryRunValidateInput, armoryRunValidation](toolSpec{
	name:   "armory_run_validate",
	route:  "POST /armory/run/validate",
	effect: toolReads,
	description: `Check an Armory attack before you create it: that the template parses, has payload positions and makes a valid request, and that the number of wordlists fits the attack type. Nothing is saved or sent. ` +
		`scope says which of the URLs it would request are out of the project's scope, as armory_run_scope does for a saved run, so set use_https as the run will. ` +
		`It takes the template's text, not its id. A problem is refused with invalid_armory_request and a message that says what to fix. ` +
		`It does not check that the wordlists exist; wordlist_list shows them.`,
}))

// armoryRunGetInput is the path of a route that reads one Armory run.
type armoryRunGetInput struct {
	ID uuid.UUID `json:"id" jsonschema:"id of the run, from armory_run_list or armory_run_create"`
	optionalProjectToken
}

var _ = declareTool(routeTool[armoryRunGetInput, armoryRun](toolSpec{
	name:   "armory_run_get",
	route:  "GET /armory/run/{id}",
	effect: toolReads,
	description: `Read one Armory run: its status, settings, template copy and progress. progress.entries counts requests sent and stored, and progress.failed_attempts those built but not sent. ` +
		`The run is over once status is complete, failed or cancelled. Pairs are stored in the background, so entries can still rise for a moment after that. complete means that every payload was tried, not that every request got through: one that fails on the network is only logged, and if entries stays at 0 the proxy listener was probably stopped.`,
}))

var _ = declareTool(routeTool[armoryRunGetInput, armoryRunScope](toolSpec{
	name:   "armory_run_scope",
	route:  "GET /armory/run/{id}/scope",
	effect: toolReads,
	description: `Check which URLs an Armory run requests are out of the project's scope, before armory_run_start. It works through the run's own payloads and sends nothing. ` +
		`Scope never holds a run back, so this is the only warning. ` +
		`URLs count once each, without their query string. out_of_scope.examples holds the first 5, each with the rule that decided, or null when the default policy did. ` +
		`complete false means that not every URL was checked, with incomplete_reason request_limit, time_limit, wordlist_error or template_error: a count of 0 is then not proof that the run stays in scope. ` +
		`The answer is the rules' own even while scope is switched off; scope_enabled says whether scope is on.`,
}))

// armoryRunTrafficInput is the path and query of
// GET /armory/run/{id}/traffic.
type armoryRunTrafficInput struct {
	ID     uuid.UUID `json:"id" jsonschema:"id of the run, from armory_run_list"`
	Limit  int       `json:"limit,omitempty" jsonschema:"pairs per page, 1 to 500; default 200"`
	Cursor string    `json:"cursor,omitempty" jsonschema:"next_cursor of the page before"`
	optionalProjectToken
}

var _ = declareTool(routeTool[armoryRunTrafficInput, trafficList](toolSpec{
	name:   "armory_run_traffic",
	route:  "GET /armory/run/{id}/traffic",
	effect: toolReads,
	description: `List the results of an Armory run: the request/response pairs it sent, oldest first, with status and size to spot the payload that behaved differently. ` +
		`Read a pair in full with traffic_get. next_cursor is null on the last page. To filter instead, search traffic_list with metadata.armory_run_id = "<run id>" in q. ` +
		`Requests that were never sent are in armory_run_failed_attempts.`,
}))

var _ = declareTool(routeTool[armoryRunGetInput, armoryFailedAttemptList](toolSpec{
	name:   "armory_run_failed_attempts",
	route:  "GET /armory/run/{id}/failed-attempts",
	effect: toolReads,
	description: `List the payloads an Armory run could not send, oldest first, because they left a gRPC, gRPC-Web or Connect message unable to encode, each with the error. ` +
		`position counts payload positions from 0. Requests that failed on the network are not here.`,
}))

// armoryRunChangeInput is the path of a route that changes one Armory run.
type armoryRunChangeInput struct {
	ID uuid.UUID `json:"id" jsonschema:"id of the run, from armory_run_list or armory_run_create"`
	requiredProjectToken
}

var _ = declareTool(routeTool[armoryRunChangeInput, armoryRun](toolSpec{
	name:   "armory_run_start",
	route:  "POST /armory/run/{id}/start",
	effect: toolDestroys, // what it sends can change the target
	description: `Start an Armory run, which sends its requests to the target. Start one only when the user asked for it and the target is in scope: Marasi's own scope rules do not hold a run back, so check it with armory_run_scope first. ` +
		`The proxy listener must be running, or nothing is sent. ` +
		`It returns as soon as the run is in progress; follow it with armory_run_get, then read armory_run_traffic. ` +
		`A run starts once, so create a new one to repeat it: one that has already run is refused with not_a_draft.`,
}))

var _ = declareTool(routeTool[armoryRunChangeInput, armoryRun](toolSpec{
	name:   "armory_run_pause",
	route:  "POST /armory/run/{id}/pause",
	effect: toolChanges,
	description: `Pause an Armory run in progress, for example when the target struggles or starts to rate limit. No new requests are sent, and those in flight finish. Continue with armory_run_resume. ` +
		`A pause lasts only while the instance runs: closing the project or stopping the service cancels the run.`,
}))

var _ = declareTool(routeTool[armoryRunChangeInput, armoryRun](toolSpec{
	name:        "armory_run_resume",
	route:       "POST /armory/run/{id}/resume",
	effect:      toolDestroys, // what it sends can change the target
	description: `Resume a paused Armory run, which sends the requests that are left, with none lost or sent twice. A cancelled or finished run cannot be resumed.`,
}))

var _ = declareTool(routeTool[armoryRunChangeInput, armoryRun](toolSpec{
	name:   "armory_run_cancel",
	route:  "POST /armory/run/{id}/cancel",
	effect: toolDestroys,
	description: `Stop an Armory run in progress or paused for good; it cannot be started or resumed again. To stop it for a while, use armory_run_pause. ` +
		`What it already sent stays in the project. The run ends just after the call, so the returned status can still be in_progress or paused; armory_run_get shows cancelled.`,
}))

var _ = declareTool(routeTool[armoryRunChangeInput, armoryID](toolSpec{
	name:   "armory_run_delete",
	route:  "DELETE /armory/run/{id}",
	effect: toolDestroys,
	description: `Delete an Armory run and its failed attempts. The requests it sent stay in the project's traffic, but armory_run_traffic no longer lists them. ` +
		`An active run is refused with run_active; cancel it first with armory_run_cancel.`,
}))

func addArmoryRoutes(mux routeMux, proxy *marasi.Proxy, events *eventBroadcaster) {
	var runMutationMu sync.Mutex
	mux.HandleFunc("GET /armory/template", func(w http.ResponseWriter, r *http.Request) {
		repo, ok := armoryRepository(proxy)
		if !ok {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		templates, err := repo.GetArmoryTemplates()
		if err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		items := make([]armoryTemplateSummary, 0, len(templates))
		for _, template := range templates {
			items = append(items, armoryTemplateSummary{
				ID: template.ID, Name: template.Name, Description: template.Description, Framing: template.Framing,
			})
		}
		writeJSON(w, r, http.StatusOK, armoryTemplateList{Items: items})
	})

	mux.HandleFunc("POST /armory/template", func(w http.ResponseWriter, r *http.Request) {
		mutation, err := decodeArmoryTemplateMutation(r, true)
		if err != nil {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_armory_request")
			return
		}
		repo, ok := armoryRepository(proxy)
		if !ok {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		id, err := uuid.NewV7()
		if err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		template := &domain.ArmoryTemplate{ID: id, Name: *mutation.Name}
		if mutation.Description != nil {
			template.Description = *mutation.Description
		}
		if mutation.RawTemplate != nil {
			template.RawTemplate = *mutation.RawTemplate
		}
		if mutation.Framing != nil {
			template.Framing = *mutation.Framing
		}
		if !validArmoryTemplate(w, r, proxy, template) {
			return
		}
		if err := repo.CreateArmoryTemplate(template); err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		response := armoryTemplateFromDomain(template)
		events.publish("armory.template.created", response)
		writeJSON(w, r, http.StatusOK, response)
	})

	mux.HandleFunc("POST /armory/template/from-pair/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		form, err := decodeFromPairForm(r)
		if err != nil {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_armory_request")
			return
		}
		template, err := proxy.CreateArmoryTemplateFromPair(id, form)
		switch {
		// GetTrafficRepo reports no open project as ErrExtensionRepoNotFound.
		case errors.Is(err, domain.ErrPairNotFound), errors.Is(err, marasi.ErrArmoryNotFound), errors.Is(err, marasi.ErrArmoryRepoNotFound), errors.Is(err, marasi.ErrExtensionRepoNotFound):
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		case errors.Is(err, marasi.ErrStreamedRequestOpen):
			writeRefusal(w, r, http.StatusConflict, "stream_request_open", "the streamed pair's request direction is still being carried; build the template once the request ends")
			return
		case err != nil:
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		response := armoryTemplateFromDomain(template)
		events.publish("armory.template.created", response)
		writeJSON(w, r, http.StatusOK, response)
	})

	mux.HandleFunc("GET /armory/template/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		repo, ok := armoryRepository(proxy)
		if !ok {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		template, err := repo.GetArmoryTemplate(id)
		if err != nil {
			writeArmoryRepositoryError(w, r, err)
			return
		}
		if template == nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		writeJSON(w, r, http.StatusOK, armoryTemplateFromDomain(template))
	})

	mux.HandleFunc("POST /armory/template/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		mutation, err := decodeArmoryTemplateMutation(r, false)
		if err != nil {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_armory_request")
			return
		}
		repo, ok := armoryRepository(proxy)
		if !ok {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		template, err := repo.GetArmoryTemplate(id)
		if err != nil {
			writeArmoryRepositoryError(w, r, err)
			return
		}
		if template == nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if mutation.Name != nil {
			template.Name = *mutation.Name
		}
		if mutation.Description != nil {
			template.Description = *mutation.Description
		}
		if mutation.RawTemplate != nil {
			template.RawTemplate = *mutation.RawTemplate
		}
		if mutation.Framing != nil {
			template.Framing = *mutation.Framing
		}
		if !validArmoryTemplate(w, r, proxy, template) {
			return
		}
		if err := repo.UpdateArmoryTemplate(template); err != nil {
			writeArmoryRepositoryError(w, r, err)
			return
		}
		response := armoryTemplateFromDomain(template)
		events.publish("armory.template.updated", response)
		writeJSON(w, r, http.StatusOK, response)
	})

	mux.HandleFunc("DELETE /armory/template/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		runMutationMu.Lock()
		defer runMutationMu.Unlock()
		repo, ok := armoryRepository(proxy)
		if !ok {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		template, err := repo.GetArmoryTemplate(id)
		if err != nil {
			writeArmoryRepositoryError(w, r, err)
			return
		}
		if template == nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		for _, runID := range proxy.Armory.ActiveRunIDs() {
			run, err := repo.GetArmoryRun(runID)
			if err != nil {
				writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
				return
			}
			if run != nil && run.TemplateID == id {
				writeErrorCode(w, r, http.StatusConflict, "template_has_active_run")
				return
			}
		}
		if err := repo.DeleteArmoryTemplate(id); err != nil {
			writeArmoryRepositoryError(w, r, err)
			return
		}
		response := armoryID{ID: id}
		events.publish("armory.template.deleted", response)
		writeJSON(w, r, http.StatusOK, response)
	})

	mux.HandleFunc("GET /armory/template/{id}/run", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		repo, ok := armoryRepository(proxy)
		if !ok {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if _, err := repo.GetArmoryTemplate(id); err != nil {
			writeArmoryRepositoryError(w, r, err)
			return
		}
		runs, err := repo.GetArmoryRuns(id)
		if err != nil {
			writeArmoryRepositoryError(w, r, err)
			return
		}
		items := make([]armoryRun, 0, len(runs))
		for _, run := range runs {
			items = append(items, armoryRunFromDomain(run))
		}
		writeJSON(w, r, http.StatusOK, armoryRunList{Items: items})
	})

	mux.HandleFunc("GET /armory/run", func(w http.ResponseWriter, r *http.Request) {
		statuses, err := parseArmoryRunStatusFilter(r)
		if err != nil {
			writeRefusal(w, r, http.StatusBadRequest, "invalid_armory_request", err.Error())
			return
		}
		armoryService, ok := armoryService(proxy)
		if !ok || armoryService.Repo() == nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		runs, err := listProjectArmoryRuns(armoryService)
		if err != nil {
			writeArmoryRepositoryError(w, r, err)
			return
		}
		items := make([]armoryRun, 0, len(runs))
		for _, run := range runs {
			if len(statuses) == 0 || statuses[run.Status] {
				items = append(items, armoryRunFromDomain(run))
			}
		}
		writeJSON(w, r, http.StatusOK, armoryRunList{Items: items})
	})

	mux.HandleFunc("POST /armory/run", func(w http.ResponseWriter, r *http.Request) {
		mutation, err := decodeArmoryRunMutation(r, true)
		if err != nil {
			writeRefusal(w, r, http.StatusBadRequest, "invalid_armory_request", err.Error())
			return
		}
		armoryService, ok := armoryService(proxy)
		if !ok {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		repo := armoryService.Repo()
		if repo == nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		template, err := repo.GetArmoryTemplate(*mutation.TemplateID)
		if err != nil {
			writeArmoryRepositoryError(w, r, err)
			return
		}
		id, err := uuid.NewV7()
		if err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		run := mutation.armoryRun(id, template.RawTemplate, template.Framing)
		if err := armoryService.ValidateRun(run); err != nil {
			writeRefusal(w, r, http.StatusBadRequest, "invalid_armory_request", err.Error())
			return
		}
		if err := repo.CreateArmoryRun(run); err != nil {
			writeArmoryRepositoryError(w, r, err)
			return
		}
		response := armoryRunFromDomain(run)
		events.publish("armory.run.created", response)
		writeJSON(w, r, http.StatusOK, response)
	})

	mux.HandleFunc("POST /armory/run/validate", func(w http.ResponseWriter, r *http.Request) {
		mutation, err := decodeArmoryRunMutation(r, false)
		if err != nil {
			writeRefusal(w, r, http.StatusBadRequest, "invalid_armory_request", err.Error())
			return
		}
		armoryService, ok := armoryService(proxy)
		if !ok || armoryService.Repo() == nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		run := mutation.armoryRun(uuid.Nil, *mutation.RawTemplate, mutation.Framing)
		if err := armoryService.ValidateRun(run); err != nil {
			writeRefusal(w, r, http.StatusBadRequest, "invalid_armory_request", err.Error())
			return
		}
		check, ok := checkArmoryRunScope(w, r, proxy, run)
		if !ok {
			return
		}
		writeJSON(w, r, http.StatusOK, armoryRunValidation{Status: "ok", Scope: check})
	})

	mux.HandleFunc("GET /armory/run/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		run, ok := getArmoryRun(w, r, proxy, id)
		if !ok {
			return
		}
		writeJSON(w, r, http.StatusOK, armoryRunFromDomain(run))
	})

	mux.HandleFunc("GET /armory/run/{id}/scope", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		run, ok := getArmoryRun(w, r, proxy, id)
		if !ok {
			return
		}
		check, ok := checkArmoryRunScope(w, r, proxy, run)
		if !ok {
			return
		}
		writeJSON(w, r, http.StatusOK, check)
	})

	mux.HandleFunc("GET /armory/run/{id}/traffic", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		limit, cursor, ok := parsePageQuery(r)
		if !ok {
			writeErrorCode(w, r, http.StatusBadRequest, "bad_request")
			return
		}
		if _, ok := getArmoryRun(w, r, proxy, id); !ok {
			return
		}
		repo, _ := armoryRepository(proxy)
		items, nextCursor, indexComplete, err := repo.ListArmoryRunTraffic(id, cursor, limit)
		if err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		writeJSON(w, r, http.StatusOK, trafficList{
			Items:      trafficSummariesFromDomain(items),
			NextCursor: nextCursor,
			Index:      &trafficIndex{Complete: indexComplete},
		})
	})

	mux.HandleFunc("GET /armory/run/{id}/failed-attempts", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		if _, ok := getArmoryRun(w, r, proxy, id); !ok {
			return
		}
		repo, _ := armoryRepository(proxy)
		attempts, err := repo.GetArmoryFailedAttempts(id)
		if err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		list := armoryFailedAttemptList{Items: make([]armoryFailedAttempt, len(attempts))}
		for i, attempt := range attempts {
			list.Items[i] = armoryFailedAttemptFromDomain(attempt)
		}
		writeJSON(w, r, http.StatusOK, list)
	})

	mux.HandleFunc("POST /armory/run/{id}/start", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		runMutationMu.Lock()
		defer runMutationMu.Unlock()
		armoryService, ok := armoryService(proxy)
		if !ok || armoryService.Repo() == nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		run, ok := getArmoryRun(w, r, proxy, id)
		if !ok {
			return
		}
		if slices.Contains(armoryService.ActiveRunIDs(), id) {
			writeErrorCode(w, r, http.StatusConflict, "run_active")
			return
		}
		if run.Status != domain.ArmoryRunDraft {
			writeErrorCode(w, r, http.StatusConflict, "not_a_draft")
			return
		}
		if err := armoryService.StartRun(id); err != nil {
			if slices.Contains(armoryService.ActiveRunIDs(), id) {
				writeErrorCode(w, r, http.StatusConflict, "run_active")
				return
			}
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		run, ok = getArmoryRun(w, r, proxy, id)
		if !ok {
			return
		}
		writeJSON(w, r, http.StatusOK, armoryRunFromDomain(run))
	})

	for _, command := range []armoryRunCommand{
		{
			action: "cancel",
			apply:  marasi.ArmoryService.CancelRun,
			refused: func(service marasi.ArmoryService, id uuid.UUID, _ error) string {
				if !slices.Contains(service.ActiveRunIDs(), id) {
					return "run_not_active"
				}
				return ""
			},
		},
		{action: "pause", apply: marasi.ArmoryService.PauseRun, refused: refusedWith(armorymanager.ErrRunNotInProgress, "run_not_in_progress")},
		{action: "resume", apply: marasi.ArmoryService.ResumeRun, refused: refusedWith(armorymanager.ErrRunNotPaused, "run_not_paused")},
	} {
		mux.HandleFunc("POST /armory/run/{id}/"+command.action, func(w http.ResponseWriter, r *http.Request) {
			id, ok := parsePathID(w, r, "id")
			if !ok {
				return
			}
			runMutationMu.Lock()
			defer runMutationMu.Unlock()
			armoryService, ok := armoryService(proxy)
			if !ok || armoryService.Repo() == nil {
				writeErrorCode(w, r, http.StatusNotFound, "not_found")
				return
			}
			if _, ok := getArmoryRun(w, r, proxy, id); !ok {
				return
			}
			if code := command.refused(armoryService, id, nil); code != "" {
				writeErrorCode(w, r, http.StatusConflict, code)
				return
			}
			if err := command.apply(armoryService, id); err != nil {
				if code := command.refused(armoryService, id, err); code != "" {
					writeErrorCode(w, r, http.StatusConflict, code)
					return
				}
				writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
				return
			}
			run, ok := getArmoryRun(w, r, proxy, id)
			if !ok {
				return
			}
			writeJSON(w, r, http.StatusOK, armoryRunFromDomain(run))
		})
	}

	mux.HandleFunc("DELETE /armory/run/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		runMutationMu.Lock()
		defer runMutationMu.Unlock()
		armoryService, ok := armoryService(proxy)
		if !ok || armoryService.Repo() == nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if _, ok := getArmoryRun(w, r, proxy, id); !ok {
			return
		}
		if slices.Contains(armoryService.ActiveRunIDs(), id) {
			writeErrorCode(w, r, http.StatusConflict, "run_active")
			return
		}
		if err := armoryService.Repo().DeleteArmoryRun(id); err != nil {
			writeArmoryRepositoryError(w, r, err)
			return
		}
		response := armoryID{ID: id}
		events.publish("armory.run.deleted", response)
		writeJSON(w, r, http.StatusOK, response)
	})
}

// checkArmoryRunScope checks the URLs run requests against the project's
// scope, or answers the request with an error.
func checkArmoryRunScope(w http.ResponseWriter, r *http.Request, proxy *marasi.Proxy, run *domain.ArmoryRun) (armoryRunScope, bool) {
	check, err := proxy.CheckArmoryRunScope(r.Context(), run)
	if err != nil {
		writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
		return armoryRunScope{}, false
	}
	body := armoryRunScope{
		ScopeEnabled:     check.ScopeEnabled,
		Complete:         check.Gap == "",
		IncompleteReason: check.Gap,
		CheckedURLs:      check.CheckedURLs,
		OutOfScope:       armoryOutOfScope{Count: check.OutOfScopeURLs, Examples: make([]armoryOutOfScopeURL, len(check.Examples))},
	}
	for i, example := range check.Examples {
		body.OutOfScope.Examples[i].URL = example.URL
		if example.Rule != nil {
			rule := scopeRuleBodyIn(proxy.Scope.State(), *example.Rule)
			body.OutOfScope.Examples[i].Rule = &rule
		}
	}
	return body, true
}

// parseArmoryRunStatusFilter reads every status query value. Each value may
// hold several comma-separated statuses. No status parameter means no filter.
func parseArmoryRunStatusFilter(r *http.Request) (map[domain.ArmoryRunStatus]bool, error) {
	values, present := r.URL.Query()["status"]
	if !present {
		return nil, nil
	}
	statuses := make(map[domain.ArmoryRunStatus]bool)
	for _, value := range values {
		for _, name := range strings.Split(value, ",") {
			status := domain.ArmoryRunStatus(name)
			switch status {
			case domain.ArmoryRunDraft, domain.ArmoryRunInProgress, domain.ArmoryRunPaused, domain.ArmoryRunCompleted, domain.ArmoryRunFailed, domain.ArmoryRunCancelled:
				statuses[status] = true
			default:
				return nil, fmt.Errorf("status %q is not draft, in_progress, paused, complete, failed or cancelled", name)
			}
		}
	}
	return statuses, nil
}

// listProjectArmoryRuns returns every run in the project, oldest first, with
// in_progress or paused reported for exactly the runs in one ActiveRunIDs
// snapshot. An active run reads paused when its row says so, and in_progress
// otherwise.
//
// The rows are read before the snapshot. A run starts by joining the active
// set before its in_progress write, and finishes by storing its final status
// before it leaves the set. So a run read as in_progress or paused but
// missing from the snapshot has finished, and is read again for its final
// status. A run in the snapshot that the rows missed was created after they
// were read, and is read on its own.
func listProjectArmoryRuns(service marasi.ArmoryService) ([]*domain.ArmoryRun, error) {
	repo := service.Repo()
	templates, err := repo.GetArmoryTemplates()
	if err != nil {
		return nil, err
	}
	var runs []*domain.ArmoryRun
	for _, template := range templates {
		templateRuns, err := repo.GetArmoryRuns(template.ID)
		if err != nil {
			return nil, err
		}
		runs = append(runs, templateRuns...)
	}

	active := make(map[uuid.UUID]bool)
	for _, id := range service.ActiveRunIDs() {
		active[id] = true
	}

	result := make([]*domain.ArmoryRun, 0, len(runs)+len(active))
	seen := make(map[uuid.UUID]bool, len(runs))
	for _, run := range runs {
		seen[run.ID] = true
		if !active[run.ID] && run.Status.Active() {
			current, err := repo.GetArmoryRun(run.ID)
			if errors.Is(err, domain.ErrArmoryRunNotFound) || (err == nil && current == nil) {
				continue
			}
			if err != nil {
				return nil, err
			}
			run = current
		}
		result = append(result, run)
	}
	for id := range active {
		if seen[id] {
			continue
		}
		run, err := repo.GetArmoryRun(id)
		if errors.Is(err, domain.ErrArmoryRunNotFound) || (err == nil && run == nil) {
			continue
		}
		if err != nil {
			return nil, err
		}
		result = append(result, run)
	}
	for _, run := range result {
		if active[run.ID] && run.Status != domain.ArmoryRunPaused {
			run.Status = domain.ArmoryRunInProgress
		}
	}
	slices.SortFunc(result, func(a, b *domain.ArmoryRun) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID.String(), b.ID.String())
	})
	return result, nil
}

func armoryService(proxy *marasi.Proxy) (marasi.ArmoryService, bool) {
	if proxy == nil {
		return nil, false
	}
	service, err := proxy.GetArmory()
	return service, err == nil && service != nil
}

func armoryRepository(proxy *marasi.Proxy) (domain.ArmoryRepository, bool) {
	armory, ok := armoryService(proxy)
	if !ok {
		return nil, false
	}
	repo := armory.Repo()
	return repo, repo != nil
}

// decodeArmoryRunMutation reads a run draft. Its errors are the refusal
// message, naming the first problem in field-name order so the answer does
// not depend on map order.
func decodeArmoryRunMutation(r *http.Request, create bool) (armoryRunMutation, error) {
	errNotObject := errors.New("the body must be one JSON object")
	var fields map[string]json.RawMessage
	if r.Body == nil || !decodeStrictJSON(r.Body, &fields) || fields == nil {
		return armoryRunMutation{}, errNotObject
	}
	mutation := armoryRunMutation{UseHTTPS: true, MaxConcurrent: 10}
	var attackTypeSet, wordlistsSet bool
	for _, name := range slices.Sorted(maps.Keys(fields)) {
		raw := fields[name]
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return armoryRunMutation{}, fmt.Errorf("%s must not be null", name)
		}
		switch name {
		case "template_id":
			if !create {
				return armoryRunMutation{}, errors.New("template_id is not accepted here; send raw_template")
			}
			var value uuid.UUID
			if json.Unmarshal(raw, &value) != nil || value == uuid.Nil {
				return armoryRunMutation{}, errors.New("template_id must be an Armory template UUID")
			}
			mutation.TemplateID = &value
		case "raw_template":
			if create {
				return armoryRunMutation{}, errors.New("raw_template is not accepted here; send template_id")
			}
			var value string
			if json.Unmarshal(raw, &value) != nil {
				return armoryRunMutation{}, errors.New("raw_template must be a string")
			}
			mutation.RawTemplate = &value
		case "framing":
			if create {
				return armoryRunMutation{}, errors.New("framing is not accepted here; the run takes its template's")
			}
			if json.Unmarshal(raw, &mutation.Framing) != nil {
				return armoryRunMutation{}, errors.New("framing must be a string")
			}
		case "attack_type":
			var value string
			if json.Unmarshal(raw, &value) != nil {
				return armoryRunMutation{}, errors.New("attack_type must be a string")
			}
			attackType, ok := domain.ParseArmoryAttackType(value)
			if !ok {
				return armoryRunMutation{}, fmt.Errorf("attack_type %q is not harpoon, broadside, tandem or maelstrom", value)
			}
			mutation.AttackType = attackType
			attackTypeSet = true
		case "wordlists":
			if json.Unmarshal(raw, &mutation.Wordlists) != nil || mutation.Wordlists == nil {
				return armoryRunMutation{}, errors.New("wordlists must be an array of wordlist names")
			}
			wordlistsSet = true
		case "use_https":
			if json.Unmarshal(raw, &mutation.UseHTTPS) != nil {
				return armoryRunMutation{}, errors.New("use_https must be true or false")
			}
		case "max_concurrent":
			if json.Unmarshal(raw, &mutation.MaxConcurrent) != nil || mutation.MaxConcurrent < 1 || mutation.MaxConcurrent > 100 {
				return armoryRunMutation{}, errors.New("max_concurrent must be a whole number from 1 to 100")
			}
		default:
			return armoryRunMutation{}, fmt.Errorf("unknown field %q", name)
		}
	}
	switch {
	case create && mutation.TemplateID == nil:
		return armoryRunMutation{}, errors.New("template_id is required")
	case !create && mutation.RawTemplate == nil:
		return armoryRunMutation{}, errors.New("raw_template is required")
	case !attackTypeSet:
		return armoryRunMutation{}, errors.New("attack_type is required")
	case !wordlistsSet:
		return armoryRunMutation{}, errors.New("wordlists is required")
	}
	return mutation, nil
}

func (mutation armoryRunMutation) armoryRun(id uuid.UUID, snapshot string, framing stream.Framing) *domain.ArmoryRun {
	return &domain.ArmoryRun{
		ID:               id,
		TemplateID:       valueOrZero(mutation.TemplateID),
		TemplateSnapshot: snapshot,
		TemplateFraming:  framing,
		UseHTTPS:         mutation.UseHTTPS,
		Wordlists:        mutation.Wordlists,
		Status:           domain.ArmoryRunDraft,
		AttackType:       mutation.AttackType,
		MaxConcurrent:    mutation.MaxConcurrent,
		CreatedAt:        time.Now(),
	}
}

func valueOrZero(value *uuid.UUID) uuid.UUID {
	if value == nil {
		return uuid.Nil
	}
	return *value
}

func getArmoryRun(w http.ResponseWriter, r *http.Request, proxy *marasi.Proxy, id uuid.UUID) (*domain.ArmoryRun, bool) {
	repo, ok := armoryRepository(proxy)
	if !ok {
		writeErrorCode(w, r, http.StatusNotFound, "not_found")
		return nil, false
	}
	run, err := repo.GetArmoryRun(id)
	if err != nil {
		writeArmoryRepositoryError(w, r, err)
		return nil, false
	}
	if run == nil {
		writeErrorCode(w, r, http.StatusNotFound, "not_found")
		return nil, false
	}
	return run, true
}

// armoryRunCommand is a control API command the Armory manager applies to a
// run, answered with the run as it is afterwards.
type armoryRunCommand struct {
	// action is the last segment of the command's route.
	action string
	// apply runs the command on the manager.
	apply func(marasi.ArmoryService, uuid.UUID) error
	// refused returns the conflict code when the run cannot take the
	// command, or "" when it can. It is asked with a nil error before apply,
	// and with apply's error after a failure.
	refused func(service marasi.ArmoryService, id uuid.UUID, err error) string
}

// refusedWith returns a refused func that answers code for an error
// wrapping refusal.
func refusedWith(refusal error, code string) func(marasi.ArmoryService, uuid.UUID, error) string {
	return func(_ marasi.ArmoryService, _ uuid.UUID, err error) string {
		if errors.Is(err, refusal) {
			return code
		}
		return ""
	}
}

// decodeFromPairForm reads the optional body of a template-from-pair
// request, {"form": "named" | "protoscope"}. An empty body, or no form,
// is "": named where a schema matches.
func decodeFromPairForm(r *http.Request) (stream.Form, error) {
	if r.Body == nil {
		return "", nil
	}
	data, err := io.ReadAll(r.Body)
	if err != nil {
		return "", errInvalidArmoryRequest
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return "", nil
	}
	var body struct {
		Form *string `json:"form"`
	}
	if !decodeStrictJSON(bytes.NewReader(data), &body) {
		return "", errInvalidArmoryRequest
	}
	if body.Form == nil {
		return "", nil
	}
	form, err := parseStatedForm(*body.Form)
	if err != nil {
		return "", errInvalidArmoryRequest
	}
	return form, nil
}

func decodeArmoryTemplateMutation(r *http.Request, requireName bool) (armoryTemplateMutation, error) {
	var fields map[string]json.RawMessage
	if r.Body == nil || !decodeStrictJSON(r.Body, &fields) || fields == nil {
		return armoryTemplateMutation{}, errInvalidArmoryRequest
	}
	var mutation armoryTemplateMutation
	for name, raw := range fields {
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return armoryTemplateMutation{}, errInvalidArmoryRequest
		}
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return armoryTemplateMutation{}, errInvalidArmoryRequest
		}
		switch name {
		case "name":
			mutation.Name = &value
		case "description":
			mutation.Description = &value
		case "raw_template":
			mutation.RawTemplate = &value
		case "framing":
			framing := stream.Framing(value)
			mutation.Framing = &framing
		default:
			return armoryTemplateMutation{}, errInvalidArmoryRequest
		}
	}
	if requireName && mutation.Name == nil || mutation.Name != nil && strings.TrimSpace(*mutation.Name) == "" {
		return armoryTemplateMutation{}, errInvalidArmoryRequest
	}
	return mutation, nil
}

func armoryTemplateFromDomain(template *domain.ArmoryTemplate) armoryTemplate {
	return armoryTemplate{
		ID:          template.ID,
		Name:        template.Name,
		Description: template.Description,
		RawTemplate: template.RawTemplate,
		Framing:     template.Framing,
	}
}

// validArmoryTemplate reports whether template may be saved, refusing the
// request with the reason when it may not. The caller has checked that the
// proxy has an Armory.
func validArmoryTemplate(w http.ResponseWriter, r *http.Request, proxy *marasi.Proxy, template *domain.ArmoryTemplate) bool {
	if err := proxy.Armory.ValidateTemplate(template); err != nil {
		writeRefusal(w, r, http.StatusBadRequest, "invalid_armory_request", err.Error())
		return false
	}
	return true
}

func armoryRunFromDomain(run *domain.ArmoryRun) armoryRun {
	wordlists := append([]string(nil), run.Wordlists...)
	if wordlists == nil {
		wordlists = make([]string, 0)
	}
	return armoryRun{
		ID:               run.ID,
		TemplateID:       run.TemplateID,
		TemplateSnapshot: run.TemplateSnapshot,
		TemplateFraming:  run.TemplateFraming,
		UseHTTPS:         run.UseHTTPS,
		Wordlists:        wordlists,
		Status:           run.Status,
		AttackType:       run.AttackType,
		MaxConcurrent:    run.MaxConcurrent,
		CreatedAt:        run.CreatedAt,
		StartedAt:        run.StartedAt,
		FinishedAt:       run.FinishedAt,
		Progress: armoryRunProgress{
			Entries:        run.Progress.Entries,
			FailedAttempts: run.Progress.FailedAttempts,
		},
	}
}

func armoryFailedAttemptFromDomain(attempt *domain.ArmoryFailedAttempt) armoryFailedAttempt {
	payloads := make([]armoryPayload, len(attempt.Payloads))
	for i, payload := range attempt.Payloads {
		payloads[i] = armoryPayload{Position: payload.Position, Value: payload.Value}
	}
	return armoryFailedAttempt{
		ID:        attempt.ID,
		RunID:     attempt.RunID,
		Payloads:  payloads,
		Error:     attempt.Error,
		CreatedAt: attempt.CreatedAt,
	}
}

// publishArmoryRunUpdated announces a run's lifecycle write.
func publishArmoryRunUpdated(events *eventBroadcaster, run *domain.ArmoryRun) {
	events.publish("armory.run.updated", armoryRunFromDomain(run))
}

// publishArmoryFailedAttempt announces a failed attempt a run recorded, as
// the traffic events announce the run's entries.
func publishArmoryFailedAttempt(events *eventBroadcaster, attempt *domain.ArmoryFailedAttempt) {
	events.publish("armory.failed_attempt.created", armoryFailedAttemptFromDomain(attempt))
}

func writeArmoryRepositoryError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, domain.ErrArmoryTemplateNotFound) || errors.Is(err, domain.ErrArmoryRunNotFound) {
		writeErrorCode(w, r, http.StatusNotFound, "not_found")
		return
	}
	writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
}
