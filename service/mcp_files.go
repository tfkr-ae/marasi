package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/tfkr-ae/marasi/internal/stagedfile"
)

// base64Content is the bytes of a file, base64 in JSON. An input of this type
// with `in:"base64-body"` is decoded and sent as the raw request body.
type base64Content []byte

var _ = typeSchema[base64Content](&jsonschema.Schema{Type: "string", ContentEncoding: "base64"})

// uploadInput is embedded in the input of a tool whose route takes a file as
// its raw body, with the filename in the query.
type uploadInput struct {
	Content  base64Content `json:"content" in:"base64-body" jsonschema:"the file's bytes in base64"`
	Filename string        `json:"filename" in:"query" jsonschema:"filename to record, such as login.png"`
	MimeType string        `json:"mime_type,omitempty" in:"header:Content-Type" jsonschema:"MIME type, such as image/png; without it the file is recorded as application/octet-stream, whatever its name"`
}

// saveToInput is embedded in the input of a tool that returns a file.
type saveToInput struct {
	SaveTo string `json:"save_to,omitempty" in:"tool" jsonschema:"absolute path on the instance machine to write the file to, instead of returning its content; its folder must exist, and an existing file is not overwritten"`
}

func (i saveToInput) savePath() string { return i.SaveTo }

// fileContent is a file a tool returns: its content, or the path it was
// saved to.
type fileContent struct {
	Filename  string        `json:"filename"`
	Encoding  string        `json:"encoding,omitempty" jsonschema:"base64; missing when the file was saved to a path"`
	MimeType  string        `json:"mime_type"`
	SizeBytes int64         `json:"size_bytes" jsonschema:"size of the file, before base64"`
	Content   base64Content `json:"content,omitzero" jsonschema:"missing when the file was saved to a path"`
	Path      string        `json:"path,omitempty" jsonschema:"where the file was saved on the instance machine"`
}

// savesFileOnly is why a tool that changes only a file it writes takes no
// project_token.
const savesFileOnly = "changes nothing but a new file at save_to"

// downloadTool returns a tool whose route answers with a file's raw bytes. In
// embeds saveToInput. filename names the file when the route does not.
//
// A spec with no effect is not marked read-only: save_to creates a file, whose
// bytes can come from captured traffic, so a client should ask first.
func downloadTool[In interface{ savePath() string }](spec toolSpec, filename string) *mcpTool {
	if spec.effect == 0 {
		spec.effect = toolChanges
		spec.noProjectToken = savesFileOnly
	}
	return customTool(spec, func(ctx context.Context, call *toolCall, input In) (fileContent, error) {
		request, err := call.request()
		if err != nil {
			return fileContent{}, err
		}
		return call.download(ctx, request, input.savePath(), filename)
	})
}

// download serves request, whose route answers with a file's raw bytes. It
// returns them, or streams them to saveTo when that is not empty. filename
// names the file when the route does not.
func (c *toolCall) download(ctx context.Context, request *controlRequest, saveTo, filename string) (fileContent, error) {
	if saveTo == "" {
		response, err := c.send(ctx, request)
		if err != nil {
			return fileContent{}, err
		}
		if err := checkComplete(response.header, int64(response.body.Len())); err != nil {
			return fileContent{}, err
		}
		return fileResult("", downloadFilename(response.header, filename), response.header.Get("Content-Type"), response.body.Bytes())
	}
	var header http.Header
	path, size, err := saveFile(saveTo, func(file io.Writer) error {
		counted := &countingWriter{Writer: file}
		response, err := c.stream(ctx, request, counted)
		if err != nil {
			return err
		}
		header = response.header
		return checkComplete(header, counted.written)
	})
	if err != nil {
		return fileContent{}, err
	}
	return savedFile(path, downloadFilename(header, filename), header.Get("Content-Type"), size), nil
}

// fileResult returns contents, or saves them to saveTo when that is not
// empty, for a tool that makes a file itself.
func fileResult(saveTo, filename, mimeType string, contents []byte) (fileContent, error) {
	if saveTo != "" {
		path, size, err := saveFile(saveTo, func(file io.Writer) error {
			_, err := file.Write(contents)
			return err
		})
		if err != nil {
			return fileContent{}, err
		}
		return savedFile(path, filename, mimeType, size), nil
	}
	if contents == nil {
		contents = []byte{} // nil would leave content out
	}
	file := savedFile("", filename, mimeType, int64(len(contents)))
	file.Encoding, file.Content = "base64", contents
	return file, nil
}

func savedFile(path, filename, mimeType string, size int64) fileContent {
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	return fileContent{Filename: filename, MimeType: mimeType, SizeBytes: size, Path: path}
}

// saveFile creates the file saveTo names with what write writes, and returns
// its path and size. The file appears only once it is complete: when write
// fails or panics, nothing is left behind.
func saveFile(saveTo string, write func(io.Writer) error) (path string, size int64, err error) {
	if path, err = checkSavePath(saveTo); err != nil {
		return "", 0, err
	}
	reader, writer := io.Pipe()
	counted := &countingWriter{Writer: writer}
	saved := make(chan error, 1)
	go func() {
		err := stagedfile.Publish(filepath.Dir(path), ".marasi-save-*", path, reader)
		reader.CloseWithError(err) // a write after a failed save fails too
		saved <- err
	}()
	written := errors.New("the file was not finished") // stays when write panics
	defer func() {
		writer.CloseWithError(written)
		// A failed write comes back through Publish, so this is every error.
		err = <-saved
		size = counted.written
		if errors.Is(err, stagedfile.ErrExists) {
			err = refuseSavePathExists(path)
		} else if err != nil {
			err = fmt.Errorf("saving %s: %w", path, err)
		}
	}()
	written = write(counted)
	return path, 0, nil
}

// checkSavePath refuses a path that cannot be saved to, before the route does
// any work.
func checkSavePath(saveTo string) (string, error) {
	if !filepath.IsAbs(saveTo) {
		return "", refuseTool("invalid_arguments", fmt.Sprintf("save_to must be an absolute path on the instance machine, not %q", saveTo))
	}
	path := filepath.Clean(saveTo)
	folder := filepath.Dir(path)
	if info, err := os.Stat(folder); err != nil {
		return "", refuseTool("invalid_arguments", fmt.Sprintf("the folder of save_to cannot be used on the instance machine: %v", err))
	} else if !info.IsDir() {
		return "", refuseTool("invalid_arguments", fmt.Sprintf("the folder of save_to, %s, is not a folder", folder))
	}
	if _, err := os.Lstat(path); err == nil {
		return "", refuseSavePathExists(path)
	}
	return path, nil
}

func refuseSavePathExists(path string) *toolRefusal {
	return refuseTool("path_already_exists", fmt.Sprintf("%s already exists on the instance machine and is not overwritten; choose another save_to", path))
}

// checkComplete reports a body shorter or longer than its route announced,
// which a client over HTTP would see as a broken download.
func checkComplete(header http.Header, size int64) error {
	announced, err := strconv.ParseInt(header.Get("Content-Length"), 10, 64)
	if err == nil && announced != size {
		return fmt.Errorf("the download ended after %d of %d bytes", size, announced)
	}
	return nil
}

func downloadFilename(header http.Header, fallback string) string {
	if _, params, err := mime.ParseMediaType(header.Get("Content-Disposition")); err == nil && params["filename"] != "" {
		return params["filename"]
	}
	return fallback
}

type countingWriter struct {
	io.Writer
	written int64
}

func (w *countingWriter) Write(data []byte) (int, error) {
	n, err := w.Writer.Write(data)
	w.written += int64(n)
	return n, err
}
