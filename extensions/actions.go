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
	{Name: "open", Signature: `{type: "pair"|"finding"|"test_case"|"launchpad", id: string} | {type: "query", query: string}`, Summary: "One item by id, or a Ledger query. Any other open is ignored, such as a web address.", VM: VMBoth},
}

// reservedEvents documents the event names of marasi:emit that Marasi gives a
// meaning.
var reservedEvents = []Entry{
	{Name: domain.ExtensionEventNotify, Signature: "(payload: {message: string, open?: open})", Summary: `Sent with marasi:emit("notify", payload) for a client to show as a notification. message is required, and a payload without one raises an error. For open, see marasi extension api actions; one in another form is left out, as is any other field. Live-only and rate limited like any extension event.`, VM: VMBoth, Effect: EffectEmit},
}
