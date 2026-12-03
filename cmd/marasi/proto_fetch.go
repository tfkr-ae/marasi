package main

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/spf13/cobra"
)

var (
	// protoFetchName is the name proto fetch adds the schema under.
	protoFetchName string
	// protoFetchHeaders are the headers proto fetch sends with the call.
	protoFetchHeaders []string
)

func init() {
	protoFetchCmd.Flags().StringVar(&protoFetchName, "name", "", "Name to add the schema under (default: the origin's host)")
	protoFetchCmd.Flags().StringArrayVarP(&protoFetchHeaders, "header", "H", nil, `Header to send with the reflection call, as "Name: value" (repeatable)`)
	protoCmd.AddCommand(protoFetchCmd)
}

var protoFetchCmd = &cobra.Command{
	Use:   "fetch ORIGIN_URL",
	Short: "Fetch a protobuf schema from an origin's reflection service",
	Long: `Fetch a protobuf schema from the gRPC server reflection service of
ORIGIN_URL (such as https://api.example) and add it to the open project,
replacing the schema of that name. It is sent only when asked, through
Marasi's own listener, so it obeys scope and the selected upstream proxy and
is stored as a streamed pair. It tries grpc.reflection.v1, then v1alpha.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		request, err := json.Marshal(struct {
			Origin  string   `json:"origin"`
			Name    string   `json:"name,omitempty"`
			Headers []string `json:"headers,omitempty"`
		}{Origin: args[0], Name: protoFetchName, Headers: protoFetchHeaders})
		if err != nil {
			return fmt.Errorf("encoding protobuf schema fetch: %w", err)
		}
		body, err := runControlRequest(cmd, http.MethodPost, "/proto/schema/fetch", "fetching protobuf schema", request)
		if err != nil {
			return err
		}
		if jsonOutput {
			return writeJSONBody(cmd, body)
		}
		var schema protoSchemaDetail
		if err := json.Unmarshal(body, &schema); err != nil {
			return fmt.Errorf("decoding protobuf schema: %w", err)
		}
		methods := "methods"
		if schema.MethodCount == 1 {
			methods = "method"
		}
		_, err = fmt.Fprintf(cmd.ErrOrStderr(), "protobuf schema %s %s from %s (%d %s)\n", schema.Name, schema.Change, schema.Origin, schema.MethodCount, methods)
		return err
	},
}
