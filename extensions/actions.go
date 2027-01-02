package extensions

import (
	"fmt"

	"github.com/tfkr-ae/marasi/domain"
)

// actionShapes documents the input and the result of an Extension action's
// route, and the open a result or a notification can carry.
var actionShapes = []Entry{
	{Name: "input", Signature: `{type: "pair"|"finding"|"test_case", ids: string[]} | {type: "project"}`, Summary: fmt.Sprintf("What a client passes to the route of an action declared in manifest.json. type is the action's on, with 1 to %d ids.", domain.MaxExtensionActionIDs), VM: VMRoutes},
	{Name: "result", Signature: "{message?: string, open?: open}", Summary: "What a client reads from the route's return value. message is shown to the researcher, and open is where the client takes them. Anything else is ignored. No permission is needed.", VM: VMRoutes},
	{Name: "open", Signature: `{type: "pair"|"finding"|"test_case"|"launchpad", id: string} | {type: "query", query: string} | {type: "interface", focus?: string}`, Summary: `One item by id, a Ledger query, or this rig's own interface (with an optional non-blank focus string; cannot target another rig). Any other open is ignored, such as a web address or an interface open with extra fields.`, VM: VMBoth},
}

// reservedEvents documents the event names of marasi:emit that Marasi gives a
// meaning.
var reservedEvents = []Entry{
	{Name: domain.ExtensionEventNotify, Signature: "(payload: {message: string, open?: open})", Summary: `Sent with marasi:emit("notify", payload) for a client to show as a notification. message is required, and a payload without one raises an error. For open, see marasi rig api actions; one in another form is left out, as is any other field. Live-only and rate limited like any rig event.`, VM: VMBoth, Effect: EffectEmit},
	{Name: domain.ExtensionEventBadge, Signature: `(payload?: {count?: integer, dot?: boolean, tone?: "neutral"|"warning"|"error"})`, Summary: `Sent with marasi:emit("badge", payload) to set or clear this rig's rail badge. count must be a non-negative integer, dot a boolean, and tone one of "neutral", "warning", or "error"; invalid values or extra fields raise an error. A payload with count 0 (or omitted) and dot false (or omitted), or {} / nil, clears the badge and emits {}. Live-only and rate limited like any rig event.`, VM: VMBoth, Effect: EffectEmit},
}
