package extensions

import (
	"github.com/Shopify/go-lua"
	"github.com/Shopify/goluago/util"
	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

// registerRepoLibrary registers the `marasi.repo` library into the Lua state.
// This library provides access to the traffic repository for querying
// request/response data.
func registerRepoLibrary(extension *Runtime, proxy ProxyService) {
	l := extension.regLuaState()
	l.Global("marasi")

	extension.newLibrary("marasi.repo", trafficLibrary(proxy))
	l.SetField(-2, "repo")
	l.Pop(1)
}

// pairArgument returns the traffic repository and the pair ID in argument 2.
func pairArgument(l *lua.State, proxy ProxyService) (domain.TrafficRepository, uuid.UUID) {
	repo, err := proxy.GetTrafficRepo()
	if err != nil {
		lua.Errorf(l, "getting traffic repo: %s", err.Error())
	}
	id, err := uuid.Parse(lua.CheckString(l, 2))
	if err != nil {
		lua.ArgumentError(l, 2, "invalid UUID")
	}
	return repo, id
}

func summaryTables(summaries []*domain.RequestResponseSummary) []map[string]any {
	result := make([]map[string]any, len(summaries))
	for i, summary := range summaries {
		result[i] = map[string]any{
			"id":           summary.ID.String(),
			"scheme":       summary.Scheme,
			"method":       summary.Method,
			"host":         summary.Host,
			"path":         summary.Path,
			"status":       summary.Status,
			"status_code":  summary.StatusCode,
			"content_type": summary.ContentType,
			"length":       summary.Length,
			"metadata":     summary.Metadata,
			"requested_at": summary.RequestedAt.UnixMilli(),
			"responded_at": summary.RespondedAt.UnixMilli(),
		}
	}
	return result
}

// trafficLibrary returns the list of Lua functions for the traffic repository.
func trafficLibrary(proxy ProxyService) []APIFunction {
	return []APIFunction{
		{Name: "get_summary", Signature: "() -> table", Summary: "Retrieves a summary of all request/response pairs in the repository.", VM: VMRoutes, Permission: domain.PermissionTrafficRead, Effect: EffectRead, Function: func(l *lua.State) int {
			repo, err := proxy.GetTrafficRepo()
			if err != nil {
				lua.Errorf(l, "getting traffic repo: %s", err.Error())
				return 0
			}

			summaries, err := repo.GetRequestResponseSummary()
			if err != nil {
				lua.Errorf(l, "getting summaries: %s", err.Error())
				return 0
			}

			util.DeepPush(l, summaryTables(summaries))
			return 1
		}},
		{Name: "get_details", Signature: "(id: string) -> table", Summary: "Retrieves full details for a specific request/response pair.", VM: VMRoutes, Permission: domain.PermissionTrafficRead, Effect: EffectRead, Function: func(l *lua.State) int {
			repo, id := pairArgument(l, proxy)

			row, err := repo.GetRequestResponseRow(id)
			if err != nil {
				lua.Errorf(l, "getting row details: %s", err.Error())
				return 0
			}
			result := map[string]any{
				"request": map[string]any{
					"id":           row.Request.ID.String(),
					"scheme":       row.Request.Scheme,
					"method":       row.Request.Method,
					"host":         row.Request.Host,
					"path":         row.Request.Path,
					"raw":          string(row.Request.Raw),
					"metadata":     row.Metadata,
					"requested_at": row.Request.RequestedAt.UnixMilli(),
				},
				"response": map[string]any{
					"id":           row.Response.ID.String(),
					"status":       row.Response.Status,
					"status_code":  row.Response.StatusCode,
					"content_type": row.Response.ContentType,
					"length":       row.Response.Length,
					"raw":          string(row.Response.Raw),
					"metadata":     row.Response.Metadata,
					"responded_at": row.Response.RespondedAt.UnixMilli(),
				},
				"metadata": row.Metadata,
				"note":     row.Note,
			}
			util.DeepPush(l, result)
			return 1
		}},
		{Name: "get_metadata", Signature: "(id: string) -> table", Summary: "Retrieves the metadata associated with a specific request/response pair.", VM: VMRoutes, Permission: domain.PermissionTrafficRead, Effect: EffectRead, Function: func(l *lua.State) int {
			repo, id := pairArgument(l, proxy)

			metadata, err := repo.GetMetadata(id)
			if err != nil {
				lua.Errorf(l, "getting metadata for %s : %s", lua.CheckString(l, 2), err.Error())
				return 0
			}
			util.DeepPush(l, metadata)
			return 1
		}},
		{Name: "set_metadata", Signature: "(id: string, metadata: table)", Summary: "Replaces the metadata for a specific request/response pair.", VM: VMRoutes, Permission: domain.PermissionTrafficWrite, Effect: EffectWrite, Function: func(l *lua.State) int {
			repo, id := pairArgument(l, proxy)

			metadata := checkMetadata(l, 3)

			err := repo.UpdateMetadata(metadata, id)
			if err != nil {
				lua.Errorf(l, "updating metadata for %s : %s", lua.CheckString(l, 2), err.Error())
				return 0
			}
			return 0
		}},
		{Name: "get_note", Signature: "(id: string) -> string", Summary: "Retrieves the note associated with a specific request/response pair.", VM: VMRoutes, Permission: domain.PermissionTrafficRead, Effect: EffectRead, Function: func(l *lua.State) int {
			repo, id := pairArgument(l, proxy)

			note, err := repo.GetNote(id)
			if err != nil {
				lua.Errorf(l, "getting note for %s : %s", lua.CheckString(l, 2), err.Error())
				return 0
			}
			util.DeepPush(l, note)
			return 1
		}},
		{Name: "set_note", Signature: "(id: string, note: string)", Summary: "Updates the note for a specific request/response pair.", VM: VMRoutes, Permission: domain.PermissionTrafficWrite, Effect: EffectWrite, Function: func(l *lua.State) int {
			repo, id := pairArgument(l, proxy)

			note := lua.CheckString(l, 3)

			err := repo.UpdateNote(id, note)
			if err != nil {
				lua.Errorf(l, "updating note for %s : %s", lua.CheckString(l, 2), err.Error())
				return 0
			}
			return 0
		}},
		{Name: "search_by_metadata", Signature: "(path: string, value: any) -> table", Summary: "Retrieves requests where the value at the specified JSON path matches the provided value. path is a JSON path such as \"$.intercepted\".", VM: VMRoutes, Permission: domain.PermissionTrafficRead, Effect: EffectRead, Function: func(l *lua.State) int {
			repo, err := proxy.GetTrafficRepo()
			if err != nil {
				lua.Errorf(l, "getting traffic repo: %s", err.Error())
				return 0
			}

			path := lua.CheckString(l, 2)
			value := GoValue(l, 3)

			summaries, err := repo.SearchByMetadata(path, value)
			if err != nil {
				lua.Errorf(l, "searching by metadata: %s", err.Error())
				return 0
			}

			util.DeepPush(l, summaryTables(summaries))
			return 1
		}},
	}
}
