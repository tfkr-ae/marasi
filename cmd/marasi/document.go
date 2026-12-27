package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
)

var (
	documentListKind              string
	documentListLimit             int
	documentListCursor            string
	documentListIncludeBody       bool
	documentCreateKind            string
	documentCreateName            string
	documentCreateDataVersion     int64
	documentCreateFile            string
	documentUpdateName            string
	documentUpdateDataVersion     int64
	documentUpdateIfMatch         string
	documentUpdateFile            string
	documentRenameName            string
	documentRenameIfMatch         string
	documentAttachmentAddFile     string
	documentAttachmentAddFilename string
	documentAttachmentAddType     string
	documentAttachmentDownloadOut string
)

const (
	documentNameDisplayLimit = 40
	documentBodyDisplayLimit = 60
	documentMaxBatchGetIDs   = 50
)

type cliDocumentMetadata struct {
	ID              string `json:"id"`
	OwnerType       string `json:"owner_type"`
	OwnerID         string `json:"owner_id"`
	Kind            string `json:"kind"`
	Name            string `json:"name"`
	Revision        int64  `json:"revision"`
	DataVersion     int64  `json:"data_version"`
	BodySize        int64  `json:"body_size"`
	AttachmentCount int64  `json:"attachment_count"`
	CreatedAt       string `json:"created_at"`
	UpdatedAt       string `json:"updated_at"`
}

type cliDocument struct {
	cliDocumentMetadata
	Body json.RawMessage `json:"body"`
}

type cliDocumentAttachmentMetadata struct {
	ID         string `json:"id"`
	DocumentID string `json:"document_id"`
	Filename   string `json:"filename"`
	MimeType   string `json:"mime_type"`
	Size       int64  `json:"size"`
	CreatedAt  string `json:"created_at"`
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

	documentAttachmentAddCmd.Flags().StringVar(&documentAttachmentAddFile, "file", "", "File to upload. Required")
	documentAttachmentAddCmd.Flags().StringVar(&documentAttachmentAddFilename, "filename", "", "Filename to record (defaults to the basename of --file)")
	documentAttachmentAddCmd.Flags().StringVar(&documentAttachmentAddType, "content-type", "", "MIME type (defaults from the file extension, else application/octet-stream)")
	documentAttachmentAddCmd.MarkFlagRequired("file")

	documentAttachmentDownloadCmd.Flags().StringVar(&documentAttachmentDownloadOut, "output", "", "File to write (defaults to the attachment filename in the current directory)")

	documentAttachmentCmd.AddCommand(
		documentAttachmentListCmd,
		documentAttachmentAddCmd,
		documentAttachmentGetCmd,
		documentAttachmentDownloadCmd,
		documentAttachmentDeleteCmd,
	)

	documentCmd.AddCommand(
		documentListCmd,
		documentGetCmd,
		documentCreateCmd,
		documentUpdateCmd,
		documentRenameCmd,
		documentDeleteCmd,
		documentBatchGetCmd,
		documentAttachmentCmd,
	)
	rootCmd.AddCommand(documentCmd)
}

var documentCmd = &cobra.Command{
	Use:   "document",
	Short: "Manage project documents and their attachments",
	Long: `Manage project documents and document attachments stored in the open project.

A document is a named, revisioned JSON record scoped to an explicit owner:
OWNER_TYPE is "client" (with a client name such as marasi-app; "marasi" is
reserved and cannot be written) or "extension" (with an installation UUID).
Every operation enforces owner isolation and returns not_found for IDs
belonging to another owner.

Document updates and renames support optimistic concurrency through --if-match
(sending the HTTP If-Match header). A stale revision fails with
revision_conflict and reports the current revision. Document attachments store
immutable binary files owned by one document without changing its revision.`,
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
		ownerPath, err := documentOwnerPath(args[0], args[1])
		if err != nil {
			return err
		}
		query := url.Values{}
		if documentListKind != "" {
			query.Set("kind", documentListKind)
		}
		if cmd.Flags().Changed("limit") {
			maxLimit := 500
			if documentListIncludeBody {
				maxLimit = 100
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
		ownerPath, err := documentOwnerPath(args[0], args[1])
		if err != nil {
			return err
		}
		rawIDs := args[2:]
		if len(rawIDs) > documentMaxBatchGetIDs {
			return fmt.Errorf("document batch-get accepts at most %d UUIDs", documentMaxBatchGetIDs)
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
		ownerPath, err := documentOwnerPath(args[0], args[1])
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
		itemPath, _, err := documentItemPath(args[0], args[1], args[2])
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
		itemPath, _, err := documentItemPath(args[0], args[1], args[2])
		if err != nil {
			return err
		}
		headers, err := documentIfMatchHeaders(documentUpdateIfMatch)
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
		itemPath, _, err := documentItemPath(args[0], args[1], args[2])
		if err != nil {
			return err
		}
		if strings.TrimSpace(documentRenameName) == "" {
			return errors.New("document rename requires a non-empty --name")
		}
		headers, err := documentIfMatchHeaders(documentRenameIfMatch)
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
		itemPath, id, err := documentItemPath(args[0], args[1], args[2])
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

var documentAttachmentCmd = &cobra.Command{
	Use:   "attachment",
	Short: "Manage immutable binary attachments on a project document",
	Long: `List, upload, inspect, download, and delete immutable binary attachments owned
by one project document. Uploading or deleting an attachment does not change
the parent document's revision.`,
	Args: cobra.NoArgs,
	RunE: showSubcommandHelp,
}

var documentAttachmentListCmd = &cobra.Command{
	Use:   "list OWNER_TYPE OWNER_ID DOC_UUID",
	Short: "List attachments on a project document",
	Long: `List metadata for all document attachments owned by DOC_UUID under OWNER_TYPE
and OWNER_ID, ordered oldest-first.

Text output prints a table with ID, FILENAME, MIME TYPE, SIZE, and CREATED AT.
An empty list prints nothing. --json prints {"items": [...]} on stdout.`,
	Args: cobra.ExactArgs(3),
	RunE: func(cmd *cobra.Command, args []string) error {
		itemPath, _, err := documentItemPath(args[0], args[1], args[2])
		if err != nil {
			return err
		}
		response, err := runControlRequest(cmd, http.MethodGet, itemPath+"/attachments", "listing document attachments", nil)
		if err != nil {
			return err
		}
		if jsonOutput {
			return writeJSONBody(cmd, response)
		}
		var list struct {
			Items []cliDocumentAttachmentMetadata `json:"items"`
		}
		if err := json.Unmarshal(response, &list); err != nil {
			return fmt.Errorf("decoding document attachments: %w", err)
		}
		table := newListTable(cmd.OutOrStdout(), "ID", "FILENAME", "MIME TYPE", "SIZE", "CREATED AT")
		for _, item := range list.Items {
			table.row(item.ID, truncateDisplay(item.Filename, documentNameDisplayLimit), item.MimeType, item.Size, item.CreatedAt)
		}
		return table.flush()
	},
}

var documentAttachmentAddCmd = &cobra.Command{
	Use:   "add OWNER_TYPE OWNER_ID DOC_UUID",
	Short: "Upload a binary file as an attachment on a project document",
	Long: `Upload a raw binary file from --file as an immutable attachment on DOC_UUID
under OWNER_TYPE and OWNER_ID. Uploading an attachment does not change the
parent document's revision.

--filename defaults to the basename of --file. --content-type defaults from the
file extension, falling back to application/octet-stream.

Text output prints a confirmation line with the new attachment UUID on stderr.
--json prints the attachment metadata object on stdout.`,
	Args: cobra.ExactArgs(3),
	RunE: func(cmd *cobra.Command, args []string) error {
		itemPath, _, err := documentItemPath(args[0], args[1], args[2])
		if err != nil {
			return err
		}
		if documentAttachmentAddFile == "" {
			return errors.New("document attachment add requires --file")
		}
		filename := documentAttachmentAddFilename
		if filename == "" {
			filename = filepath.Base(documentAttachmentAddFile)
		}
		contentType := documentAttachmentAddType
		if contentType == "" {
			contentType = mime.TypeByExtension(filepath.Ext(documentAttachmentAddFile))
			if contentType == "" {
				contentType = "application/octet-stream"
			}
		}
		file, err := os.Open(documentAttachmentAddFile)
		if err != nil {
			return fmt.Errorf("opening attachment file: %w", err)
		}
		defer file.Close()
		endpoint := itemPath + "/attachments?" + url.Values{"filename": {filename}}.Encode()
		response, err := sendControlRequest(cmd, http.MethodPost, endpoint, "adding document attachment", contentType, file, http.StatusOK)
		if err != nil {
			return err
		}
		if jsonOutput {
			return writeJSONBody(cmd, response)
		}
		var meta cliDocumentAttachmentMetadata
		if err := json.Unmarshal(response, &meta); err != nil {
			return fmt.Errorf("decoding document attachment: %w", err)
		}
		_, err = fmt.Fprintf(cmd.ErrOrStderr(), "document attachment %s added\n", meta.ID)
		return err
	},
}

var documentAttachmentGetCmd = &cobra.Command{
	Use:   "get OWNER_TYPE OWNER_ID DOC_UUID ATTACHMENT_UUID",
	Short: "Get metadata for one document attachment",
	Long: `Fetch metadata for one document attachment belonging to DOC_UUID under
OWNER_TYPE and OWNER_ID.

Text output prints id, document_id, filename, mime_type, size, and created_at
lines on stdout. --json prints the metadata object on stdout.`,
	Args: cobra.ExactArgs(4),
	RunE: func(cmd *cobra.Command, args []string) error {
		attPath, _, err := documentAttachmentPath(args[0], args[1], args[2], args[3])
		if err != nil {
			return err
		}
		response, err := runControlRequest(cmd, http.MethodGet, attPath, "getting document attachment", nil)
		if err != nil {
			return err
		}
		if jsonOutput {
			return writeJSONBody(cmd, response)
		}
		var meta cliDocumentAttachmentMetadata
		if err := json.Unmarshal(response, &meta); err != nil {
			return fmt.Errorf("decoding document attachment: %w", err)
		}
		_, err = fmt.Fprintf(
			cmd.OutOrStdout(),
			"id: %s\ndocument_id: %s\nfilename: %s\nmime_type: %s\nsize: %d\ncreated_at: %s\n",
			meta.ID, meta.DocumentID, meta.Filename, meta.MimeType, meta.Size, meta.CreatedAt,
		)
		return err
	},
}

var documentAttachmentDownloadCmd = &cobra.Command{
	Use:   "download OWNER_TYPE OWNER_ID DOC_UUID ATTACHMENT_UUID",
	Short: "Download raw bytes of one document attachment",
	Long: `Download raw bytes of one document attachment to --output, or to the
attachment's filename in the current directory when --output is omitted.

Prints the written file path on stdout. Does not support --json.`,
	Args: cobra.ExactArgs(4),
	RunE: func(cmd *cobra.Command, args []string) error {
		if jsonOutput {
			return errors.New("document attachment download does not support --json")
		}
		attPath, _, err := documentAttachmentPath(args[0], args[1], args[2], args[3])
		if err != nil {
			return err
		}
		output := documentAttachmentDownloadOut
		if output == "" {
			metaBody, err := runControlRequest(cmd, http.MethodGet, attPath, "getting document attachment", nil)
			if err != nil {
				return err
			}
			var meta cliDocumentAttachmentMetadata
			if err := json.Unmarshal(metaBody, &meta); err != nil || meta.Filename == "" {
				return errors.New("decoding document attachment response")
			}
			output = filepath.Join(".", filepath.Base(meta.Filename))
		}
		contents, err := runControlRequest(cmd, http.MethodGet, attPath+"/content", "downloading document attachment", nil)
		if err != nil {
			return err
		}
		if err := os.WriteFile(output, contents, 0o600); err != nil {
			return fmt.Errorf("writing document attachment: %w", err)
		}
		_, err = fmt.Fprintln(cmd.OutOrStdout(), output)
		return err
	},
}

var documentAttachmentDeleteCmd = &cobra.Command{
	Use:   "delete OWNER_TYPE OWNER_ID DOC_UUID ATTACHMENT_UUID",
	Short: "Delete one document attachment",
	Long: `Delete one document attachment from DOC_UUID under OWNER_TYPE and OWNER_ID
without changing the parent document's revision.

Text output prints a confirmation line on stderr. --json prints
{"id": "...", "document_id": "..."} on stdout.`,
	Args: cobra.ExactArgs(4),
	RunE: func(cmd *cobra.Command, args []string) error {
		attPath, attID, err := documentAttachmentPath(args[0], args[1], args[2], args[3])
		if err != nil {
			return err
		}
		response, err := runControlRequest(cmd, http.MethodDelete, attPath, "deleting document attachment", nil)
		if err != nil {
			return err
		}
		return writeConfirmation(cmd, response, "document attachment %s deleted\n", attID)
	},
}

func documentAttachmentPath(ownerType, ownerID, rawDocID, rawAttID string) (string, string, error) {
	itemPath, _, err := documentItemPath(ownerType, ownerID, rawDocID)
	if err != nil {
		return "", "", err
	}
	attID, err := parseServiceID(rawAttID)
	if err != nil {
		return "", "", err
	}
	return itemPath + "/attachments/" + attID, attID, nil
}

func documentOwnerPath(ownerType, ownerID string) (string, error) {
	if ownerType != "client" && ownerType != "extension" {
		return "", fmt.Errorf("invalid owner type %q: must be client or extension", ownerType)
	}
	if strings.TrimSpace(ownerID) == "" {
		return "", errors.New("owner id cannot be empty")
	}
	return "/documents/" + url.PathEscape(ownerType) + "/" + url.PathEscape(ownerID), nil
}

func documentItemPath(ownerType, ownerID, rawID string) (string, string, error) {
	ownerPath, err := documentOwnerPath(ownerType, ownerID)
	if err != nil {
		return "", "", err
	}
	id, err := parseServiceID(rawID)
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

func documentIfMatchHeaders(raw string) (http.Header, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		raw = raw[1 : len(raw)-1]
	}
	if raw == "" {
		return nil, errors.New(`invalid --if-match: expected a positive integer revision, such as 1 or "1"`)
	}
	for i := range len(raw) {
		if raw[i] < '0' || raw[i] > '9' {
			return nil, fmt.Errorf("invalid --if-match %q: expected a positive integer revision", raw)
		}
	}
	rev, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || rev < 1 {
		return nil, fmt.Errorf("invalid --if-match %q: expected a positive integer revision", raw)
	}
	headers := make(http.Header, 1)
	headers.Set("If-Match", `"`+strconv.FormatInt(rev, 10)+`"`)
	return headers, nil
}
