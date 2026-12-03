package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"

	"github.com/spf13/cobra"
)

// protoAddDescriptorSet is the descriptor set file proto add reads.
var protoAddDescriptorSet string

// protoSchemaSummary is a protobuf schema as the list shows it.
type protoSchemaSummary struct {
	Name        string `json:"name"`
	Source      string `json:"source"`
	Origin      string `json:"origin"`
	MethodCount int    `json:"method_count"`
	AddedAt     string `json:"added_at"`
}

// protoSchemaDetail is one protobuf schema as get and add return it.
type protoSchemaDetail struct {
	protoSchemaSummary
	Services []struct {
		Name    string `json:"name"`
		Methods []struct {
			Name            string `json:"name"`
			Path            string `json:"path"`
			Input           string `json:"input"`
			Output          string `json:"output"`
			ClientStreaming bool   `json:"client_streaming"`
			ServerStreaming bool   `json:"server_streaming"`
		} `json:"methods"`
	} `json:"services"`
	Messages []string `json:"messages"`
	Change   string   `json:"change"`
}

func init() {
	protoAddCmd.Flags().StringVar(&protoAddDescriptorSet, "descriptor-set", "", "Descriptor set file to add, as protoc -o or buf build -o writes it")
	protoAddCmd.MarkFlagRequired("descriptor-set")
	protoCmd.AddCommand(protoListCmd, protoGetCmd, protoAddCmd, protoRemoveCmd)
	rootCmd.AddCommand(protoCmd)
}

var protoCmd = &cobra.Command{
	Use:   "proto",
	Short: "Manage the open project's protobuf schemas",
	Long: `Manage the open project's protobuf schemas. A gRPC, gRPC-Web or Connect
pair whose path names a method a schema defines shows its protobuf stream
messages in their named form, with field names, including pairs captured
before the schema was added. No two schemas define the same method.`,
}

var protoListCmd = &cobra.Command{
	Use:   "list",
	Short: "List protobuf schemas with their source and method count",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		body, err := runControlRequest(cmd, http.MethodGet, "/proto/schema", "listing protobuf schemas", nil)
		if err != nil {
			return err
		}
		if jsonOutput {
			return writeJSONBody(cmd, body)
		}
		var list struct {
			Items []protoSchemaSummary `json:"items"`
		}
		if err := json.Unmarshal(body, &list); err != nil {
			return fmt.Errorf("decoding protobuf schemas: %w", err)
		}
		table := newListTable(cmd.OutOrStdout(), "NAME", "SOURCE", "METHODS", "ADDED AT")
		for _, schema := range list.Items {
			table.row(schema.Name, protoSchemaSource(schema), schema.MethodCount, schema.AddedAt)
		}
		return table.flush()
	},
}

var protoGetCmd = &cobra.Command{
	Use:   "get NAME",
	Short: "Get a protobuf schema's services, methods and message types",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		body, err := runControlRequest(cmd, http.MethodGet, "/proto/schema/"+url.PathEscape(args[0]), "getting protobuf schema", nil)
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
		return writeProtoSchema(cmd.OutOrStdout(), schema)
	},
}

var protoAddCmd = &cobra.Command{
	Use:   "add NAME --descriptor-set FILE",
	Short: "Add a protobuf schema, replacing the one of that name",
	Long: `Add a protobuf schema named NAME to the open project from a descriptor
set (protoc -o, buf build -o; include imports with --include_imports), or
replace the schema of that name. The file is read here and its contents
sent, so it works with --remote. A schema that defines a method another
schema already defines is refused, naming the methods and that schema.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		set, err := os.ReadFile(protoAddDescriptorSet)
		if err != nil {
			return fmt.Errorf("reading descriptor set: %w", err)
		}
		request, err := json.Marshal(struct {
			Name          string `json:"name"`
			DescriptorSet string `json:"descriptor_set"`
		}{Name: args[0], DescriptorSet: base64.StdEncoding.EncodeToString(set)})
		if err != nil {
			return fmt.Errorf("encoding protobuf schema request: %w", err)
		}
		body, err := runControlRequest(cmd, http.MethodPost, "/proto/schema", "adding protobuf schema", request)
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
		_, err = fmt.Fprintf(cmd.ErrOrStderr(), "protobuf schema %s %s (%d %s)\n", schema.Name, schema.Change, schema.MethodCount, methods)
		return err
	},
}

var protoRemoveCmd = &cobra.Command{
	Use:   "remove NAME",
	Short: "Remove a protobuf schema",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		body, err := runControlRequest(cmd, http.MethodDelete, "/proto/schema/"+url.PathEscape(args[0]), "removing protobuf schema", nil)
		if err != nil {
			return err
		}
		if jsonOutput {
			return writeJSONBody(cmd, body)
		}
		_, err = fmt.Fprintf(cmd.ErrOrStderr(), "protobuf schema %s removed\n", args[0])
		return err
	},
}

// protoSchemaSource is a schema's source kind, followed by its origin for
// a reflection fetch.
func protoSchemaSource(schema protoSchemaSummary) string {
	if schema.Origin != "" {
		return schema.Source + " " + schema.Origin
	}
	return schema.Source
}

// writeProtoSchema writes a schema's fields, then each service with its
// methods as rpc signatures and their paths, then its message types.
func writeProtoSchema(w io.Writer, schema protoSchemaDetail) error {
	if _, err := fmt.Fprintf(w, "name: %s\nsource: %s\nadded_at: %s\nservices:\n", schema.Name, protoSchemaSource(schema.protoSchemaSummary), schema.AddedAt); err != nil {
		return err
	}
	for _, service := range schema.Services {
		if _, err := fmt.Fprintf(w, "  %s\n", service.Name); err != nil {
			return err
		}
		for _, method := range service.Methods {
			input, output := method.Input, method.Output
			if method.ClientStreaming {
				input = "stream " + input
			}
			if method.ServerStreaming {
				output = "stream " + output
			}
			if _, err := fmt.Fprintf(w, "    %s(%s) returns (%s)  %s\n", method.Name, input, output, method.Path); err != nil {
				return err
			}
		}
	}
	if _, err := io.WriteString(w, "messages:\n"); err != nil {
		return err
	}
	for _, message := range schema.Messages {
		if _, err := fmt.Fprintf(w, "  %s\n", message); err != nil {
			return err
		}
	}
	return nil
}
