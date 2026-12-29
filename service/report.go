package service

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/report"
)

// reportTemplateList is the body of GET /report/template and of every change
// to the templates.
type reportTemplateList struct {
	Items []report.TemplateInfo `json:"items"`
}

const reportTemplatesOnly = "changes only the machine's report templates"

var _ = declareTool(routeTool[noInput, reportTemplateList](toolSpec{
	name:   "report_template_list",
	route:  "GET /report/template",
	effect: toolReads,
	description: `List the report templates report_export can use, by name, with each one's size in bytes. ` +
		`Templates belong to the instance machine, not to the project. default_template.md is the bundled Markdown one.`,
}))

var _ = declareTool(pathOrContentTool[reportTemplateList](toolSpec{
	name:           "report_template_add",
	route:          "POST /report/template",
	effect:         toolDestroys, // path takes the file away from where it was
	noProjectToken: reportTemplatesOnly,
	description: `Add a report template for report_export, and return every template. ` +
		`A template is a Go text/template file of any text format, such as Markdown or HTML, that reads .Metadata, .Findings and .TestCases. ` +
		`Pass either path or name and content. path moves the file: it is gone from where it was, so copy it first if the original must stay, and the template takes its file name. ` +
		`content can be about 27 MiB at most, since the whole call is limited to that; for a larger file use path. ` +
		`The extension of the name decides the extension of the report. An existing template is never replaced; remove it first with report_template_remove. ` +
		`The template is not checked here: a mistake in it is refused by report_export, which says what is wrong.`,
}))

// reportTemplateRemoveInput is the path of DELETE /report/template/{name}.
type reportTemplateRemoveInput struct {
	Name string `json:"name" jsonschema:"name of the template, from report_template_list"`
}

var _ = declareTool(routeTool[reportTemplateRemoveInput, reportTemplateList](toolSpec{
	name:           "report_template_remove",
	route:          "DELETE /report/template/{name}",
	effect:         toolDestroys,
	noProjectToken: reportTemplatesOnly,
	description: `Delete a report template file from the instance machine for good, and return the templates that are left. ` +
		`Every project on the machine shares it. Only default_template.md can be brought back, with report_template_restore.`,
}))

var _ = declareTool(routeTool[noInput, reportTemplateList](toolSpec{
	name:           "report_template_restore",
	route:          "POST /report/template/restore",
	effect:         toolDestroys, // edits to default_template.md are lost
	noProjectToken: reportTemplatesOnly,
	description: `Restore the default report template: write the bundled default_template.md again, and return every template. ` +
		`Use it when that template was removed or broken. Any edits to it are lost; other templates stay as they are.`,
}))

// reportExportInput is the body of POST /report.
type reportExportInput struct {
	reportExportRequest
	saveToInput
	optionalProjectToken
}

var _ = declareTool(customTool(toolSpec{
	name:           "report_export",
	route:          "POST /report",
	effect:         toolChanges,
	noProjectToken: savesFileOnly,
	description: `Export (generate) the assessment report: render every finding of the open project, and its test cases, with a template. ` +
		`It is marked as a draft unless is_draft is false. The default template prints the linked requests and responses whole, so set truncate_length when bodies are large. ` +
		`Returns the file in base64, or with save_to writes it to a path on the instance machine and returns the path and size; prefer save_to, since a report can be large. ` +
		`Findings and test cases cannot be picked one by one: include_test_cases leaves out all test cases.`,
}, func(ctx context.Context, call *toolCall, input reportExportInput) (fileContent, error) {
	request, err := call.request()
	if err != nil {
		return fileContent{}, err
	}
	// The route does not name the file, and only the template knows its format.
	return call.download(ctx, request, input.SaveTo, "report"+filepath.Ext(input.Template))
}))

func addReportRoutes(mux routeMux, proxy *marasi.Proxy, events *eventBroadcaster) {
	mux.HandleFunc("GET /report/template", func(w http.ResponseWriter, r *http.Request) {
		query, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil || len(query) != 0 {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_report_template_request")
			return
		}
		generator, ok := reportGenerator(proxy)
		if !ok {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		items, err := generator.ListTemplateDetails()
		if err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		writeJSON(w, r, http.StatusOK, reportTemplateList{Items: items})
	})

	mux.HandleFunc("POST /report/template", func(w http.ResponseWriter, r *http.Request) {
		path, name, ok := parseAddRequest(r)
		if !ok {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_report_template_request"})
			return
		}
		generator, ok := reportGenerator(proxy)
		if !ok {
			writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		}
		var err error
		if name != "" {
			err = generator.UploadTemplate(name, r.Body)
		} else {
			err = generator.AddTemplate(path)
		}
		if err != nil {
			switch {
			case errors.Is(err, report.ErrTemplateAlreadyExists):
				writeJSON(w, r, http.StatusConflict, map[string]string{"error": "report_template_already_exists"})
			case errors.Is(err, report.ErrInvalidTemplateSource):
				writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_report_template_request"})
			case errors.Is(err, os.ErrNotExist):
				writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "not_found"})
			default:
				writeJSON(w, r, http.StatusInternalServerError, map[string]string{"error": "internal_server_error"})
			}
			return
		}
		writeReportTemplates(w, r, generator, events, "report.template.added")
	})

	mux.HandleFunc("DELETE /report/template/{name}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		query, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil || len(query) != 0 || !report.ValidTemplateName(name) {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_report_template_request"})
			return
		}
		if !emptyRequestBody(r) {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_report_template_request"})
			return
		}
		generator, ok := reportGenerator(proxy)
		if !ok {
			writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		}
		if err := generator.RemoveTemplate(name); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "not_found"})
			} else {
				writeJSON(w, r, http.StatusInternalServerError, map[string]string{"error": "internal_server_error"})
			}
			return
		}
		writeReportTemplates(w, r, generator, events, "report.template.removed")
	})

	mux.HandleFunc("POST /report/template/restore", func(w http.ResponseWriter, r *http.Request) {
		query, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil || len(query) != 0 {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_report_template_request"})
			return
		}
		if !emptyRequestBody(r) {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_report_template_request"})
			return
		}
		generator, ok := reportGenerator(proxy)
		if !ok {
			writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		}
		if err := report.RestoreDefaultTemplate(generator); err != nil {
			writeJSON(w, r, http.StatusInternalServerError, map[string]string{"error": "internal_server_error"})
			return
		}
		writeReportTemplates(w, r, generator, events, "report.template.restored")
	})

	mux.HandleFunc("POST /report", func(w http.ResponseWriter, r *http.Request) {
		query, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil || len(query) != 0 {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_report_request")
			return
		}
		var request reportExportRequest
		if !decodeStrictJSON(r.Body, &request) {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_report_request")
			return
		}
		export, err := request.parsed()
		if err != nil {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_report_request")
			return
		}
		if proxy == nil || proxy.ReportGenerator == nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		repo, err := proxy.GetReportingRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		raw, err := proxy.ReportGenerator.LoadTemplate(export.template)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				writeErrorCode(w, r, http.StatusNotFound, "not_found")
			} else {
				writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			}
			return
		}
		findings, err := repo.ListFindings()
		if err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		testCases := []*domain.TestCase{}
		if export.includeTestCases {
			testCases, err = repo.ListTestCases()
			if err != nil {
				writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
				return
			}
		}
		rendered, err := proxy.ReportGenerator.Execute(raw, &domain.ReportPayload{
			Metadata: domain.ReportMetadata{
				Title:            export.title,
				Client:           export.client,
				Type:             export.assessmentType,
				IsDraft:          export.isDraft,
				Scope:            export.scope,
				Assessor:         export.assessor,
				Start:            export.start,
				End:              export.end,
				CreatedAt:        export.createdAt,
				TruncateLength:   export.truncateLength,
				CustomProperties: export.customProperties,
			},
			TestCases: testCases,
			Findings:  findings,
		})
		if err != nil {
			writeJSON(w, r, http.StatusBadRequest, struct {
				Error   string `json:"error"`
				Message string `json:"message"`
			}{Error: "invalid_report_request", Message: err.Error()})
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(rendered)
	})
}

// reportExportRequest is the body of POST /report.
//
// CreatedAt is an RFC3339 time. Its offset is kept, so a template prints it in
// the client's zone rather than the instance machine's. Without it, the export
// time is stamped in the instance machine's zone.
//
// CustomProperties reaches the template as .Metadata.CustomProperties. When it
// holds include_test_cases, that key is set to the top-level IncludeTestCases
// (default true), which also decides whether test cases are listed.
type reportExportRequest struct {
	Template         string         `json:"template" jsonschema:"name of the template, from report_template_list, such as default_template.md"`
	Title            string         `json:"title,omitempty" jsonschema:"title written into the report"`
	Client           string         `json:"client,omitempty" jsonschema:"client name written into the report"`
	Type             string         `json:"type,omitempty" jsonschema:"assessment type written into the report, such as Web application"`
	Scope            string         `json:"scope,omitempty" jsonschema:"assessment scope written into the report as text; it does not filter anything"`
	Assessor         string         `json:"assessor,omitempty" jsonschema:"assessor name written into the report"`
	Start            string         `json:"start" jsonschema:"first day of the assessment, as YYYY-MM-DD"`
	End              string         `json:"end" jsonschema:"last day of the assessment, as YYYY-MM-DD"`
	IsDraft          *bool          `json:"is_draft,omitempty" jsonschema:"mark the report as a draft; default true, so pass false for the final one"`
	TruncateLength   *int           `json:"truncate_length,omitempty" jsonschema:"most bytes of each request, response or message to print; default 0 prints them whole"`
	IncludeTestCases *bool          `json:"include_test_cases,omitempty" jsonschema:"list the test cases as well as the findings; default true"`
	CreatedAt        *string        `json:"created_at,omitempty" jsonschema:"creation time written into the report, as RFC 3339, whose offset is kept; default is now, in the instance machine's time zone"`
	CustomProperties map[string]any `json:"custom_properties,omitempty" jsonschema:"values for a template that reads .Metadata.CustomProperties; its include_test_cases key is overridden by include_test_cases"`
}

type parsedReportExport struct {
	template         string
	title            string
	client           string
	assessmentType   string
	scope            string
	assessor         string
	start            time.Time
	end              time.Time
	isDraft          bool
	truncateLength   int
	includeTestCases bool
	createdAt        time.Time
	customProperties map[string]any
}

func (request reportExportRequest) parsed() (parsedReportExport, error) {
	if !report.ValidTemplateName(request.Template) {
		return parsedReportExport{}, report.ErrInvalidTemplateName
	}
	start, err := time.Parse(time.DateOnly, request.Start)
	if err != nil {
		return parsedReportExport{}, err
	}
	end, err := time.Parse(time.DateOnly, request.End)
	if err != nil {
		return parsedReportExport{}, err
	}
	truncateLength := 0
	if request.TruncateLength != nil {
		if *request.TruncateLength < 0 {
			return parsedReportExport{}, errors.New("negative truncate length")
		}
		truncateLength = *request.TruncateLength
	}
	isDraft := true
	if request.IsDraft != nil {
		isDraft = *request.IsDraft
	}
	includeTestCases := true
	if request.IncludeTestCases != nil {
		includeTestCases = *request.IncludeTestCases
	}
	createdAt := time.Now()
	if request.CreatedAt != nil {
		createdAt, err = time.Parse(time.RFC3339, *request.CreatedAt)
		if err != nil {
			return parsedReportExport{}, err
		}
	}
	customProperties := map[string]any{}
	for key, value := range request.CustomProperties {
		customProperties[key] = value
	}
	if _, ok := customProperties[includeTestCasesProperty]; ok {
		customProperties[includeTestCasesProperty] = includeTestCases
	}
	return parsedReportExport{
		template:         request.Template,
		title:            request.Title,
		client:           request.Client,
		assessmentType:   request.Type,
		scope:            request.Scope,
		assessor:         request.Assessor,
		start:            start,
		end:              end,
		isDraft:          isDraft,
		truncateLength:   truncateLength,
		includeTestCases: includeTestCases,
		createdAt:        createdAt,
		customProperties: customProperties,
	}, nil
}

// includeTestCasesProperty is the custom property v1 templates read. The
// top-level include_test_cases overrides it so the template and the listed
// test cases agree.
const includeTestCasesProperty = "include_test_cases"

// writeReportTemplates answers a change to the report templates with the list
// it leaves, and publishes that list as event.
func writeReportTemplates(w http.ResponseWriter, r *http.Request, generator *report.Generator, events *eventBroadcaster, event string) {
	items, err := generator.ListTemplateDetails()
	if err != nil {
		writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
		return
	}
	response := reportTemplateList{Items: items}
	events.publish(event, response)
	writeJSON(w, r, http.StatusOK, response)
}

func reportGenerator(proxy *marasi.Proxy) (*report.Generator, bool) {
	if proxy == nil {
		return nil, false
	}
	generator, ok := proxy.ReportGenerator.(*report.Generator)
	return generator, ok
}

func invalidReportTemplatePath(path string) bool {
	const prefix = "/report/template/"
	if !strings.HasPrefix(path, prefix) {
		return false
	}
	return !report.ValidTemplateName(strings.TrimPrefix(path, prefix))
}
