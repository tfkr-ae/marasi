package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"github.com/tfkr-ae/marasi/domain"
)

var (
	documentListKind          string
	documentListLimit         int
	documentListCursor        string
	documentListIncludeBody   bool
	documentCreateKind        string
	documentCreateName        string
	documentCreateDataVersion int64
	documentCreateFile        string
	documentUpdateName        string
	documentUpdateDataVersion int64
	documentUpdateIfMatch     string
	documentUpdateFile        string
	documentRenameName        string
	documentRenameIfMatch     string
)

const (
	// documentNameDisplayLimit caps kind, name, and filename columns in tabular
	// terminal output so wide rows stay readable.
	documentNameDisplayLimit = 40
	// documentBodyDisplayLimit caps compact JSON body previews in tabular
	// terminal output so large bodies do not flood the screen.
	documentBodyDisplayLimit = 60
)

type cliDocumentMetadata struct {
	ID              string                   `json:"id"`
	OwnerType       domain.DocumentOwnerType `json:"owner_type"`
	OwnerID         string                   `json:"owner_id"`
	Kind            string                   `json:"kind"`
	Name            string                   `json:"name"`
	Revision        int64                    `json:"revision"`
	DataVersion     int64                    `json:"data_version"`
	BodySize        int64                    `json:"body_size"`
	AttachmentCount int64                    `json:"attachment_count"`
	CreatedAt       string                   `json:"created_at"`
	UpdatedAt       string                   `json:"updated_at"`
}

type cliDocument struct {
	cliDocumentMetadata
	Body json.RawMessage `json:"body"`
}

func init() {
	documentListCmd.Flags().StringVar(&documentListKind, "kind", "", "List only documents of this kind")
	documentListCmd.Flags().IntVar(&documentListLimit, "limit", 0, "Maximum number of documents to return (1-500, or 1-100 with --include-body)")
	documentListCmd.Flags().StringVar(&documentListCursor, "cursor", "", "Opaque pagination cursor from a previous next_cursor")
	documentListCmd.Flags().BoolVar(&documentListIncludeBody, "include-body", false, "Include each document's JSON body (caps limit at 100 and response bodies at 16 MiB)")

	documentCreateCmd.Flags().StringVar(&documentCreateKind, "kind", "", "Immutable document kind, such as drawing or recipe. Required")
	documentCreateCmd.Flags().StringVar(&documentCreateName, "name", "", "Document name. Required")
	documentCreateCmd.Flags().Int64Var(&documentCreateDataVersion, "data-version", 1, "Caller-defined integer schema version (>= 1)")
	documentCreateCmd.Flags().StringVar(&documentCreateFile, "file", "", "Read the JSON body from a file")
	documentCreateCmd.MarkFlagRequired("kind")
	documentCreateCmd.MarkFlagRequired("name")

	documentUpdateCmd.Flags().StringVar(&documentUpdateName, "name", "", "New document name (omit to preserve the existing name)")
	documentUpdateCmd.Flags().Int64Var(&documentUpdateDataVersion, "data-version", 0, "New caller-defined integer schema version >= 1 (omit to preserve the existing version)")
	documentUpdateCmd.Flags().StringVar(&documentUpdateIfMatch, "if-match", "", "Expected current revision for optimistic concurrency (sent as If-Match; conflicts fail with revision_conflict)")
	documentUpdateCmd.Flags().StringVar(&documentUpdateFile, "file", "", "Read the JSON body from a file")

	documentRenameCmd.Flags().StringVar(&documentRenameName, "name", "", "New document name. Required")
	documentRenameCmd.Flags().StringVar(&documentRenameIfMatch, "if-match", "", "Expected current revision for optimistic concurrency (sent as If-Match; conflicts fail with revision_conflict)")
	documentRenameCmd.MarkFlagRequired("name")

	documentCmd.AddCommand(
		documentListCmd,
		documentGetCmd,
		documentCreateCmd,
		documentUpdateCmd,
		documentRenameCmd,
		documentDeleteCmd,
		documentBatchGetCmd,
	)
	rootCmd.AddCommand(documentCmd)
}

var documentCmd = &cobra.Command{
	Use:   "document",
	Short: "Manage project documents and their attachments",
	Long: `Manage project documents and document attachments stored in the open project.

A document is a named, revisioned JSON record scoped to an explicit owner:
OWNER_TYPE is "client" (with a client name such as marasi-app; "marasi" is
reserved and cannot be written) or "extension" (with an installation UUID, or
the package ID of an installed extension).
Every operation enforces owner isolation and returns not_found for IDs
belonging to another owner.

Document updates and renames support optimistic concurrency through --if-match
(sending the HTTP If-Match header). A stale revision fails with
revision_conflict and reports the current revision. Document attachments store
immutable binary files owned by one document without changing its revision.

An extension's settings are its one document of kind marasi.settings. Writes to
it are checked against the extension's manifest, and "extension settings set" is
the easier way to change it.`,
	Args: cobra.NoArgs,
	RunE: showSubcommandHelp,
}

var documentListCmd = &cobra.Command{
	Use:   "list OWNER_TYPE OWNER_ID",
	Short: "List an owner's project documents newest-updated first",
	Long: `List project documents belonging to OWNER_TYPE ("client" or "extension") and
OWNER_ID, ordered newest-updated first (updated_at DESC, id DESC).

Metadata only is returned by default (default limit 200, max 500). Pass
--include-body to include each document's JSON body (default and max limit 100,
with a 16 MiB response body budget that returns next_cursor to continue).

Text output prints a table with ID, KIND, NAME, REV, VER, BODY SIZE,
ATTACHMENTS, UPDATED AT (and BODY when --include-body is set). When more pages
exist, next_cursor=<token> is written to stderr. An empty list prints nothing.
--json prints {"items": [...], "next_cursor": ...} on stdout.`,
	Args: cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		ownerPath, err := documentOwnerPath(cmd, args[0], args[1])
		if err != nil {
			return err
		}
		query := url.Values{}
		if documentListKind != "" {
			query.Set("kind", documentListKind)
		}
		if cmd.Flags().Changed("limit") {
			maxLimit := domain.MaxDocumentListLimit
			if documentListIncludeBody {
				maxLimit = domain.MaxDocumentIncludeBodyLimit
			}
			if documentListLimit < 1 || documentListLimit > maxLimit {
				return fmt.Errorf("invalid limit %d: must be between 1 and %d", documentListLimit, maxLimit)
			}
			query.Set("limit", strconv.Itoa(documentListLimit))
		}
		if documentListCursor != "" {
			query.Set("cursor", documentListCursor)
		}
		if documentListIncludeBody {
			query.Set("include_body", "true")
		}
		path := ownerPath
		if encoded := query.Encode(); encoded != "" {
			path += "?" + encoded
		}
		response, err := runControlRequest(cmd, http.MethodGet, path, "listing documents", nil)
		if err != nil {
			return err
		}
		if jsonOutput {
			return writeJSONBody(cmd, response)
		}
		return writeDocumentListHuman(response, documentListIncludeBody, cmd.OutOrStdout(), cmd.ErrOrStderr())
	},
}

var documentBatchGetCmd = &cobra.Command{
	Use:   "batch-get OWNER_TYPE OWNER_ID UUID [UUID...]",
	Short: "Fetch up to 50 project documents by UUID in request order",
	Long: `Fetch up to 50 project documents belonging to OWNER_TYPE and OWNER_ID by UUID.

Matching documents are returned in request order with duplicate IDs collapsed.
Missing IDs and IDs belonging to another owner are silently omitted. Responses
exceeding the 16 MiB aggregate body cap fail with response_too_large.

Text output prints a table with ID, KIND, NAME, REV, VER, BODY SIZE,
ATTACHMENTS, UPDATED AT, and shortened BODY. An empty result prints nothing.
--json prints {"items": [...]} on stdout.`,
	Args: cobra.MinimumNArgs(3),
	RunE: func(cmd *cobra.Command, args []string) error {
		ownerPath, err := documentOwnerPath(cmd, args[0], args[1])
		if err != nil {
			return err
		}
		rawIDs := args[2:]
		if len(rawIDs) > domain.MaxDocumentBatchGetIDs {
			return fmt.Errorf("document batch-get accepts at most %d UUIDs", domain.MaxDocumentBatchGetIDs)
		}
		ids := make([]string, len(rawIDs))
		for i, rawID := range rawIDs {
			id, err := parseServiceID(rawID)
			if err != nil {
				return err
			}
			ids[i] = id
		}
		payload, err := json.Marshal(struct {
			IDs []string `json:"ids"`
		}{IDs: ids})
		if err != nil {
			return fmt.Errorf("encoding batch-get request: %w", err)
		}
		response, err := runControlRequest(cmd, http.MethodPost, ownerPath+"/batch-get", "batch-getting documents", payload)
		if err != nil {
			return err
		}
		if jsonOutput {
			return writeJSONBody(cmd, response)
		}
		return writeDocumentListHuman(response, true, cmd.OutOrStdout(), cmd.ErrOrStderr())
	},
}

func writeDocumentListHuman(body []byte, includeBody bool, stdout, stderr io.Writer) error {
	var page struct {
		Items      []cliDocument `json:"items"`
		NextCursor *string       `json:"next_cursor"`
	}
	if err := json.Unmarshal(body, &page); err != nil {
		return fmt.Errorf("decoding document list: %w", err)
	}
	columns := []string{"ID", "KIND", "NAME", "REV", "VER", "BODY SIZE", "ATTACHMENTS", "UPDATED AT"}
	if includeBody {
		columns = append(columns, "BODY")
	}
	table := newListTable(stdout, columns...)
	for _, item := range page.Items {
		cells := []any{
			item.ID,
			truncateDisplay(item.Kind, documentNameDisplayLimit),
			truncateDisplay(item.Name, documentNameDisplayLimit),
			item.Revision,
			item.DataVersion,
			item.BodySize,
			item.AttachmentCount,
			item.UpdatedAt,
		}
		if includeBody {
			cells = append(cells, truncateDisplay(compactJSON(item.Body), documentBodyDisplayLimit))
		}
		table.row(cells...)
	}
	if err := table.flush(); err != nil {
		return err
	}
	if page.NextCursor != nil && *page.NextCursor != "" {
		_, err := fmt.Fprintf(stderr, "next_cursor=%s\n", *page.NextCursor)
		return err
	}
	return nil
}

var documentCreateCmd = &cobra.Command{
	Use:   "create OWNER_TYPE OWNER_ID [JSON]",
	Short: "Create a project document",
	Long: `Create a new project document for OWNER_TYPE ("client" or "extension") and
OWNER_ID with an immutable --kind, a --name, and a validated JSON body.

Pass the JSON body via exactly one of JSON, --file, or piped stdin.
--data-version sets the caller-defined schema version (defaults to 1).

Text output prints a confirmation line with the new UUID and revision 1 on
stderr. --json prints the created document object on stdout.`,
	Example: `  marasi document create client marasi-app --kind drawing --name "Auth Flow" '{"elements":[]}'
  marasi document create client marasi-app --kind recipe --name "Decode JWT" --data-version 2 --file recipe.json
  jq -c . scene.json | marasi document create client marasi-app --kind drawing --name "Threat Model"`,
	Args: cobra.RangeArgs(2, 3),
	RunE: func(cmd *cobra.Command, args []string) error {
		ownerPath, err := documentOwnerPath(cmd, args[0], args[1])
		if err != nil {
			return err
		}
		if strings.TrimSpace(documentCreateKind) == "" {
			return errors.New("document create requires a non-empty --kind")
		}
		if strings.TrimSpace(documentCreateName) == "" {
			return errors.New("document create requires a non-empty --name")
		}
		var dataVersion *int64
		if cmd.Flags().Changed("data-version") {
			if documentCreateDataVersion < 1 {
				return errors.New("data-version must be at least 1")
			}
			v := documentCreateDataVersion
			dataVersion = &v
		}
		rawBody, err := readDocumentJSONBody(cmd, documentCreateFile, args[2:])
		if err != nil {
			return err
		}
		payload, err := json.Marshal(struct {
			Kind        string          `json:"kind"`
			Name        string          `json:"name"`
			Body        json.RawMessage `json:"body"`
			DataVersion *int64          `json:"data_version,omitempty"`
		}{
			Kind:        documentCreateKind,
			Name:        documentCreateName,
			Body:        json.RawMessage(rawBody),
			DataVersion: dataVersion,
		})
		if err != nil {
			return fmt.Errorf("encoding document: %w", err)
		}
		response, err := runControlRequest(cmd, http.MethodPost, ownerPath, "creating document", payload)
		if err != nil {
			return err
		}
		if jsonOutput {
			return writeJSONBody(cmd, response)
		}
		var doc cliDocument
		if err := json.Unmarshal(response, &doc); err != nil {
			return fmt.Errorf("decoding document: %w", err)
		}
		_, err = fmt.Fprintf(cmd.ErrOrStderr(), "document %s created (revision %d)\n", doc.ID, doc.Revision)
		return err
	},
}

var documentGetCmd = &cobra.Command{
	Use:   "get OWNER_TYPE OWNER_ID UUID",
	Short: "Get one project document with its body",
	Long: `Fetch one project document belonging to OWNER_TYPE and OWNER_ID.

Text output prints metadata lines (id, owner, kind, name, revision,
data_version, body_size, attachments, created_at, updated_at) followed by the
compact JSON body. --json prints the full document object on stdout.`,
	Args: cobra.ExactArgs(3),
	RunE: func(cmd *cobra.Command, args []string) error {
		itemPath, _, err := documentItemPath(cmd, args[0], args[1], args[2])
		if err != nil {
			return err
		}
		response, err := runControlRequest(cmd, http.MethodGet, itemPath, "getting document", nil)
		if err != nil {
			return err
		}
		if jsonOutput {
			return writeJSONBody(cmd, response)
		}
		var doc cliDocument
		if err := json.Unmarshal(response, &doc); err != nil {
			return fmt.Errorf("decoding document: %w", err)
		}
		_, err = fmt.Fprintf(
			cmd.OutOrStdout(),
			"id: %s\nowner: %s/%s\nkind: %s\nname: %s\nrevision: %d\ndata_version: %d\nbody_size: %d\nattachments: %d\ncreated_at: %s\nupdated_at: %s\nbody: %s\n",
			doc.ID, doc.OwnerType, doc.OwnerID, doc.Kind, doc.Name, doc.Revision, doc.DataVersion, doc.BodySize, doc.AttachmentCount, doc.CreatedAt, doc.UpdatedAt, compactJSON(doc.Body),
		)
		return err
	},
}

var documentUpdateCmd = &cobra.Command{
	Use:   "update OWNER_TYPE OWNER_ID UUID [JSON]",
	Short: "Replace a project document's JSON body (and optionally name or data version)",
	Long: `Replace the JSON body of an existing project document belonging to OWNER_TYPE
and OWNER_ID, incrementing its revision atomically.

Pass the JSON body via exactly one of JSON, --file, or piped stdin.
--name and --data-version are optional; omitting either preserves its stored
value. A document's kind is immutable after creation.

Pass --if-match REV (a positive integer, bare or quoted such as 3 or "3") to
require that the document's current revision matches REV. If another writer
already updated the document, the service refuses with HTTP 412
revision_conflict and reports the current revision.

Text output prints a confirmation line with the updated revision on stderr.
--json prints the updated document object on stdout.`,
	Example: `  marasi document update client marasi-app "$DOC_ID" --if-match 1 '{"elements":[1]}'
  marasi document update client marasi-app "$DOC_ID" --name "Auth Flow v2" --data-version 2 --file scene.json`,
	Args: cobra.RangeArgs(3, 4),
	RunE: func(cmd *cobra.Command, args []string) error {
		itemPath, _, err := documentItemPath(cmd, args[0], args[1], args[2])
		if err != nil {
			return err
		}
		headers, err := documentIfMatchHeaders(cmd.Flags().Changed("if-match"), documentUpdateIfMatch)
		if err != nil {
			return err
		}
		var name *string
		if cmd.Flags().Changed("name") {
			if strings.TrimSpace(documentUpdateName) == "" {
				return errors.New("document update --name cannot be empty")
			}
			v := documentUpdateName
			name = &v
		}
		var dataVersion *int64
		if cmd.Flags().Changed("data-version") {
			if documentUpdateDataVersion < 1 {
				return errors.New("data-version must be at least 1")
			}
			v := documentUpdateDataVersion
			dataVersion = &v
		}
		rawBody, err := readDocumentJSONBody(cmd, documentUpdateFile, args[3:])
		if err != nil {
			return err
		}
		payload, err := json.Marshal(struct {
			Name        *string         `json:"name,omitempty"`
			Body        json.RawMessage `json:"body"`
			DataVersion *int64          `json:"data_version,omitempty"`
		}{
			Name:        name,
			Body:        json.RawMessage(rawBody),
			DataVersion: dataVersion,
		})
		if err != nil {
			return fmt.Errorf("encoding document update: %w", err)
		}
		response, err := runControlRequestWithHeaders(cmd, http.MethodPut, itemPath, "updating document", headers, payload)
		if err != nil {
			return err
		}
		if jsonOutput {
			return writeJSONBody(cmd, response)
		}
		var doc cliDocument
		if err := json.Unmarshal(response, &doc); err != nil {
			return fmt.Errorf("decoding document: %w", err)
		}
		_, err = fmt.Fprintf(cmd.ErrOrStderr(), "document %s updated (revision %d)\n", doc.ID, doc.Revision)
		return err
	},
}

var documentRenameCmd = &cobra.Command{
	Use:   "rename OWNER_TYPE OWNER_ID UUID",
	Short: "Rename a project document without re-sending its body",
	Long: `Rename an existing project document belonging to OWNER_TYPE and OWNER_ID
without uploading its JSON body, incrementing its revision atomically.

Pass --if-match REV (a positive integer, bare or quoted) to require that the
current revision matches REV; stale revisions fail with HTTP 412
revision_conflict and report the current revision.

Text output prints a confirmation line with the new revision on stderr.
--json prints the updated document metadata object on stdout.`,
	Args: cobra.ExactArgs(3),
	RunE: func(cmd *cobra.Command, args []string) error {
		itemPath, _, err := documentItemPath(cmd, args[0], args[1], args[2])
		if err != nil {
			return err
		}
		if strings.TrimSpace(documentRenameName) == "" {
			return errors.New("document rename requires a non-empty --name")
		}
		headers, err := documentIfMatchHeaders(cmd.Flags().Changed("if-match"), documentRenameIfMatch)
		if err != nil {
			return err
		}
		payload, err := json.Marshal(struct {
			Name string `json:"name"`
		}{Name: documentRenameName})
		if err != nil {
			return fmt.Errorf("encoding document rename: %w", err)
		}
		response, err := runControlRequestWithHeaders(cmd, http.MethodPost, itemPath+"/rename", "renaming document", headers, payload)
		if err != nil {
			return err
		}
		if jsonOutput {
			return writeJSONBody(cmd, response)
		}
		var meta cliDocumentMetadata
		if err := json.Unmarshal(response, &meta); err != nil {
			return fmt.Errorf("decoding document metadata: %w", err)
		}
		_, err = fmt.Fprintf(cmd.ErrOrStderr(), "document %s renamed (revision %d)\n", meta.ID, meta.Revision)
		return err
	},
}

var documentDeleteCmd = &cobra.Command{
	Use:   "delete OWNER_TYPE OWNER_ID UUID",
	Short: "Delete a project document and its attachments",
	Long: `Delete one project document belonging to OWNER_TYPE and OWNER_ID.
All document attachments owned by that document are removed automatically.

Text output prints a confirmation line on stderr. --json prints {"id": "..."}
on stdout.`,
	Args: cobra.ExactArgs(3),
	RunE: func(cmd *cobra.Command, args []string) error {
		itemPath, id, err := documentItemPath(cmd, args[0], args[1], args[2])
		if err != nil {
			return err
		}
		response, err := runControlRequest(cmd, http.MethodDelete, itemPath, "deleting document", nil)
		if err != nil {
			return err
		}
		return writeConfirmation(cmd, response, "document %s deleted\n", id)
	},
}

// documentOwnerPath returns the path of an owner's documents. An extension
// owner is an installation UUID or a package ID.
func documentOwnerPath(cmd *cobra.Command, ownerType, ownerID string) (string, error) {
	typed := domain.DocumentOwnerType(ownerType)
	if typed != domain.DocumentOwnerClient && typed != domain.DocumentOwnerExtension {
		return "", fmt.Errorf("invalid owner type %q: must be %s or %s", ownerType, domain.DocumentOwnerClient, domain.DocumentOwnerExtension)
	}
	if strings.TrimSpace(ownerID) == "" {
		return "", errors.New("owner id cannot be empty")
	}
	if typed == domain.DocumentOwnerExtension {
		var err error
		if ownerID, err = resolveExtensionID(cmd, ownerID); err != nil {
			return "", err
		}
	}
	return "/documents/" + url.PathEscape(string(typed)) + "/" + url.PathEscape(ownerID), nil
}

func documentItemPath(cmd *cobra.Command, ownerType, ownerID, rawID string) (string, string, error) {
	id, err := parseServiceID(rawID)
	if err != nil {
		return "", "", err
	}
	ownerPath, err := documentOwnerPath(cmd, ownerType, ownerID)
	if err != nil {
		return "", "", err
	}
	return ownerPath + "/" + id, id, nil
}

func readDocumentJSONBody(cmd *cobra.Command, file string, trailing []string) ([]byte, error) {
	raw, err := textInput{what: "body", file: file}.read(cmd, trailing)
	if err != nil {
		return nil, err
	}
	if !json.Valid([]byte(raw)) {
		return nil, errors.New("the body is not valid JSON")
	}
	return []byte(raw), nil
}

func documentIfMatchHeaders(changed bool, raw string) (http.Header, error) {
	if !changed {
		return nil, nil
	}
	rev, err := domain.ParseDocumentIfMatch(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid --if-match %q: expected a positive integer revision", raw)
	}
	headers := make(http.Header, 1)
	headers.Set("If-Match", `"`+strconv.FormatInt(rev, 10)+`"`)
	return headers, nil
}
