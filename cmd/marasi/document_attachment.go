package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"
	"github.com/tfkr-ae/marasi/domain"
)

var (
	documentAttachmentAddFile     string
	documentAttachmentAddFilename string
	documentAttachmentAddType     string
	documentAttachmentDownloadOut string
)

type cliDocumentAttachmentMetadata struct {
	ID         string `json:"id"`
	DocumentID string `json:"document_id"`
	Filename   string `json:"filename"`
	MimeType   string `json:"mime_type"`
	Size       int64  `json:"size"`
	CreatedAt  string `json:"created_at"`
}

func init() {
	documentAttachmentAddCmd.Flags().StringVar(&documentAttachmentAddFile, "file", "", "File to upload. Required")
	documentAttachmentAddCmd.Flags().StringVar(&documentAttachmentAddFilename, "filename", "", "Filename to record (defaults to the basename of --file)")
	documentAttachmentAddCmd.Flags().StringVar(&documentAttachmentAddType, "content-type", "", "MIME type (defaults from the filename or file extension, else application/octet-stream)")
	documentAttachmentAddCmd.MarkFlagRequired("file")

	documentAttachmentDownloadCmd.Flags().StringVar(&documentAttachmentDownloadOut, "output", "", "File to write (defaults to the attachment filename in the current directory)")

	documentAttachmentCmd.AddCommand(
		documentAttachmentListCmd,
		documentAttachmentAddCmd,
		documentAttachmentGetCmd,
		documentAttachmentDownloadCmd,
		documentAttachmentDeleteCmd,
	)
	documentCmd.AddCommand(documentAttachmentCmd)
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
		itemPath, _, err := documentItemPath(cmd, args[0], args[1], args[2])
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
filename extension, falling back to the --file extension and then
application/octet-stream.

Text output prints a confirmation line with the new attachment UUID on stderr.
--json prints the attachment metadata object on stdout.`,
	Args: cobra.ExactArgs(3),
	RunE: func(cmd *cobra.Command, args []string) error {
		itemPath, _, err := documentItemPath(cmd, args[0], args[1], args[2])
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
			contentType = mime.TypeByExtension(filepath.Ext(filename))
			if contentType == "" {
				contentType = mime.TypeByExtension(filepath.Ext(documentAttachmentAddFile))
			}
			if contentType == "" {
				contentType = domain.DefaultDocumentAttachmentMimeType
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
		attPath, _, err := documentAttachmentPath(cmd, args[0], args[1], args[2], args[3])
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
		attPath, _, err := documentAttachmentPath(cmd, args[0], args[1], args[2], args[3])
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
		attPath, attID, err := documentAttachmentPath(cmd, args[0], args[1], args[2], args[3])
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

func documentAttachmentPath(cmd *cobra.Command, ownerType, ownerID, rawDocID, rawAttID string) (string, string, error) {
	attID, err := parseServiceID(rawAttID)
	if err != nil {
		return "", "", err
	}
	itemPath, _, err := documentItemPath(cmd, ownerType, ownerID, rawDocID)
	if err != nil {
		return "", "", err
	}
	return itemPath + "/attachments/" + attID, attID, nil
}
