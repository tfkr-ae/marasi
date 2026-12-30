package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"github.com/tfkr-ae/marasi/domain"
)

const (
	// contentTypeDisplayLimit is the widest content type traffic types prints.
	contentTypeDisplayLimit = 80

	sitemapBuildingNotice      = "notice: the sitemap is still building; counts may be incomplete"
	sourceBuildingNotice       = "notice: older pairs are still being checked for their source; --exclude-source may leave some in"
	indexBuildingNotice        = "notice: the traffic index is still building; text results may be incomplete"
	messageIndexBuildingNotice = "notice: the message index is still building; text results may be incomplete"
)

var (
	trafficSitemapNodes  []string
	trafficSitemapScope  string
	trafficSitemapFilter *trafficQueryFlags
	trafficSitemapLimit  string
	trafficSitemapCursor string

	trafficCountFilter *trafficQueryFlags
	trafficCountAfter  string
	trafficCountBy     string
	trafficCountGroups []string

	trafficValidateQuery         string
	trafficValidateExclude       []string
	trafficValidateExcludeSource []string
	trafficTypesExcludeSource    []string
	trafficValidateOrderBy       string
	trafficValidateScope         string
)

func init() {
	flags := trafficSitemapCmd.Flags()
	flags.StringArrayVar(&trafficSitemapNodes, "node", nil, "Name of the node whose children to list; omit for the origins, repeat to list several levels")
	flags.StringVar(&trafficSitemapScope, "scope", "", "Levels read: all lists every child, matching only the children with -q matches; all by default, matching with -q")
	flags.StringVar(&trafficSitemapLimit, "limit", "100", "Maximum number of children to return, from 1 to 500")
	flags.StringVar(&trafficSitemapCursor, "cursor", "", "next_cursor from an earlier page")

	trafficSitemapFilter = addTrafficQueryFlags(trafficSitemapCmd, true)

	trafficCountFilter = addTrafficQueryFlags(trafficCountCmd, false)
	trafficCountCmd.Flags().StringVar(&trafficCountAfter, "after", "", "Count only pairs with an id above this UUID, such as a page's as_of")
	trafficCountCmd.Flags().StringVar(&trafficCountBy, "by", "", "Count the pairs per value of a field, one of "+strings.Join(domain.CountFields, ", ")+", or per origin and path with path")
	trafficCountCmd.Flags().StringArrayVar(&trafficCountGroups, "matched-in", nil, "Also count the pairs whose matched_in names a source of this comma-joined group; repeat for more groups")

	flags = trafficValidateCmd.Flags()
	flags.StringVarP(&trafficValidateQuery, "query", "q", "", "AIP-160 query to check; see traffic list --help, websocket messages --help, or stream messages --help")
	flags.StringArrayVar(&trafficValidateExclude, "exclude", nil, "Content type exclusion to check (scope traffic only); repeat for more")
	flags.StringArrayVar(&trafficValidateExcludeSource, "exclude-source", nil, "Source exclusion to check (scope traffic only); repeat for more")
	flags.StringVar(&trafficValidateOrderBy, "order-by", "", "Sort to check (scope traffic only), as traffic list --order-by takes it")
	flags.StringVar(&trafficValidateScope, "scope", "traffic", "Query scope: traffic, websocket_message, or stream_message")

	addExcludeSourceFlag(trafficTypesCmd, &trafficTypesExcludeSource)

	trafficCmd.AddCommand(trafficSitemapCmd, trafficCountCmd, trafficTypesCmd, trafficValidateCmd)
}

var trafficSitemapCmd = &cobra.Command{
	Use:   "sitemap",
	Short: "List the children of a sitemap node, most pairs first",
	Long: `List the children of a sitemap node, most pairs first. Without --node it
lists the origins, such as https://api.example.com. Pass a printed name
back with --node to list that node's children.

Each row is the name, the pairs in its subtree, the pairs among them with a
5xx response, and + when the node has children.

-q counts only the pairs that match a query, as in traffic list, and needs
--as-of, the as_of of the traffic list page you looked at. --exclude leaves
content types out of the counts, and --exclude-source leaves out sources.

Paging: stderr shows next_cursor; pass it back with --cursor.

Repeat --node, or pass --scope, to read several levels in one call. Each
level prints under a "# <node>" line, and each row adds the matching pairs
and 5xx responses, or - without -q, and SCOPE: in or out under the
project's scope as it is now, judged on the node's own URL, with a
placeholder such as {int} taken as literal text. While scope is switched
off, every node is in. The scope status of the pairs themselves is the
in_scope field of traffic list -q. With -q, --scope matching (the default)
lists only the children with matches, and --scope all lists every child,
counted over all traffic, with its matching counts. --exclude and
--exclude-source apply to both counts. A node that does not exist prints as (missing).`,
	Example: `  marasi traffic sitemap
  marasi traffic sitemap --node 'https://api.example.com/users/{int}'
  marasi traffic sitemap -q 'status_code >= 500' --as-of "$AS_OF"
  marasi traffic sitemap --node '' --node https://api.example.com --scope all -q 'status_code >= 500' --as-of "$AS_OF"`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		limit, err := parsePageLimit(trafficSitemapLimit)
		if err != nil {
			return err
		}
		if len(trafficSitemapNodes) > 1 || cmd.Flags().Changed("scope") {
			return runSitemapLevels(cmd, limit)
		}
		query := url.Values{}
		query.Set("limit", limit)
		if len(trafficSitemapNodes) == 1 {
			query.Set("node", trafficSitemapNodes[0])
		}
		if trafficSitemapCursor != "" {
			query.Set("cursor", trafficSitemapCursor)
		}
		if err := trafficSitemapFilter.addTo(cmd, query); err != nil {
			return err
		}
		body, err := runControlRequest(cmd, http.MethodGet, "/traffic/sitemap?"+query.Encode(), "listing sitemap", nil)
		if err != nil {
			return err
		}
		if jsonOutput {
			return writeJSONBody(cmd, body)
		}
		return writeSitemapHuman(body, cmd.OutOrStdout(), cmd.ErrOrStderr())
	},
}

var trafficCountCmd = &cobra.Command{
	Use:   "count",
	Short: "Count the pairs that match a query",
	Long: `Count the pairs that match a query, as traffic list takes it. A count
past the service's cap prints with a trailing +.

--as-of counts only pairs at or below an id; --after counts only pairs
above one. Pass a traffic list page's as_of with --after to count the
matches captured since that page.

--by status_code, --by length or --by grpc_status counts the matching
pairs per value of that field, most pairs first, with no cap. A pair with
no value yet, such as one with no response, counts under -; so does a pair
that is not gRPC under --by grpc_status. stderr shows the as_of the counts
stop at; pass it back with --as-of to count the same pairs again. --by does
not take --after.

--by path counts the matching pairs per origin (scheme://host) and path
without its query, the path a protobuf schema matches a gRPC method by,
most pairs first, with no cap. A pair with an empty path counts under -.

--matched-in request_head,request_body also counts the matching pairs whose
matched_in (see traffic list) names any source of that group. A pair counts
once per group however many of its sources matched. Repeat it for up to 10
groups, each printed as a row under the total with the same cap. A query with
no positive content or cross-source condition has no matched_in, so it prints
the total alone with a notice on stderr. --by does not take --matched-in.`,
	Example: `  marasi traffic count -q 'status_code >= 500'
  marasi traffic count --after "$AS_OF"
  marasi traffic count -q zephyr --matched-in request_head,request_body --matched-in note,metadata
  marasi traffic count --by status_code -q 'metadata.armory_run_id = "'"$RUN"'"'
  marasi traffic count --by grpc_status -q 'metadata.armory_run_id = "'"$RUN"'"'
  marasi traffic count --by path -q 'request_framing = "grpc" OR request_framing = "grpc-web" OR request_framing = "connect"'`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		query := url.Values{}
		if err := trafficCountFilter.addTo(cmd, query); err != nil {
			return err
		}
		if cmd.Flags().Changed("by") {
			if len(trafficCountGroups) > 0 {
				return errors.New("--by does not take --matched-in")
			}
			return runTrafficCountByField(cmd, query)
		}
		for _, group := range trafficCountGroups {
			query.Add("matched_in", group)
		}
		if cmd.Flags().Changed("after") {
			if trafficCountAfter == "" {
				return errors.New("--after is empty; pass a pair UUID")
			}
			after, err := parseServiceID(trafficCountAfter)
			if err != nil {
				return err
			}
			query.Set("after", after)
		}
		body, err := runControlRequest(cmd, http.MethodGet, "/traffic/count?"+query.Encode(), "counting traffic", nil)
		if err != nil {
			return err
		}
		if jsonOutput {
			return writeJSONBody(cmd, body)
		}
		var count struct {
			Count  int  `json:"count"`
			Capped bool `json:"capped"`
			Index  struct {
				Complete bool `json:"complete"`
			} `json:"index"`
			Sitemap *struct {
				Complete bool `json:"complete"`
			} `json:"sitemap"`
			Source    *jobNotice `json:"source"`
			MatchedIn []struct {
				Sources []string `json:"sources"`
				Count   int      `json:"count"`
				Capped  bool     `json:"capped"`
			} `json:"matched_in"`
		}
		if err := json.Unmarshal(body, &count); err != nil {
			return fmt.Errorf("decoding traffic count: %w", err)
		}
		if _, err := fmt.Fprintln(cmd.OutOrStdout(), cappedCount(count.Count, count.Capped)); err != nil {
			return err
		}
		if len(count.MatchedIn) > 0 {
			table := newListTable(cmd.OutOrStdout(), "MATCHED IN", "PAIRS")
			for _, group := range count.MatchedIn {
				table.row(strings.Join(group.Sources, ","), cappedCount(group.Count, group.Capped))
			}
			if err := table.flush(); err != nil {
				return err
			}
		} else if len(trafficCountGroups) > 0 {
			fmt.Fprintln(cmd.ErrOrStderr(), noMatchedInNotice)
		}
		writeSourceNotice(cmd.ErrOrStderr(), count.Source)
		if count.Sitemap != nil && !count.Sitemap.Complete {
			fmt.Fprintln(cmd.ErrOrStderr(), sitemapBuildingNotice)
		}
		if !count.Index.Complete {
			fmt.Fprintln(cmd.ErrOrStderr(), indexBuildingNotice)
		}
		return nil
	},
}

// noMatchedInNotice explains a count asked for matched_in groups whose query
// gives no pair a matched_in.
const noMatchedInNotice = "notice: the query has no positive content or cross-source condition, so no pair has a matched_in to count"

// cappedCount prints a count, with a trailing + when it is capped.
func cappedCount(count int, capped bool) string {
	if capped {
		return fmt.Sprintf("%d+", count)
	}
	return fmt.Sprint(count)
}

// countByPath is the --by value that counts by origin and path rather than
// by a field.
const countByPath = "path"

// runTrafficCountByField runs traffic count --by: it counts the pairs that
// match query per value of the --by field, or per origin and path.
func runTrafficCountByField(cmd *cobra.Command, query url.Values) error {
	if trafficCountBy != countByPath && !slices.Contains(domain.CountFields, trafficCountBy) {
		return fmt.Errorf("--by must be one of %s, %s", strings.Join(domain.CountFields, ", "), countByPath)
	}
	if cmd.Flags().Changed("after") {
		return errors.New("--by does not take --after; pass --as-of")
	}
	if trafficCountBy == countByPath {
		return runTrafficCountByPath(cmd, query)
	}
	query.Set("field", trafficCountBy)
	body, err := runControlRequest(cmd, http.MethodGet, "/traffic/count/by-field?"+query.Encode(), "counting traffic by "+trafficCountBy, nil)
	if err != nil {
		return err
	}
	if jsonOutput {
		return writeJSONBody(cmd, body)
	}
	var counts struct {
		Items []struct {
			Value string `json:"value"`
			Count int    `json:"count"`
		} `json:"items"`
		groupedCountFooter
	}
	if err := json.Unmarshal(body, &counts); err != nil {
		return fmt.Errorf("decoding traffic counts: %w", err)
	}
	table := newListTable(cmd.OutOrStdout(), strings.ToUpper(strings.ReplaceAll(trafficCountBy, "_", " ")), "PAIRS")
	for _, item := range counts.Items {
		value := item.Value
		if value == "" {
			value = "-"
		}
		table.row(value, item.Count)
	}
	if err := table.flush(); err != nil {
		return err
	}
	writeGroupedCountNotices(cmd, counts.groupedCountFooter)
	return nil
}

// jobNotice is the completeness of a background job a read depends on.
type jobNotice struct {
	Complete bool `json:"complete"`
}

// writeSourceNotice prints a notice when source, which a read reports when it
// leaves out a source, is not complete.
func writeSourceNotice(stderr io.Writer, source *jobNotice) {
	if source != nil && !source.Complete {
		fmt.Fprintln(stderr, sourceBuildingNotice)
	}
}

// groupedCountFooter is what a grouped count reports besides its items.
type groupedCountFooter struct {
	AsOf  *string `json:"as_of"`
	Index struct {
		Complete bool `json:"complete"`
	} `json:"index"`
	Sitemap *struct {
		Complete bool `json:"complete"`
	} `json:"sitemap"`
	Source *jobNotice `json:"source"`
}

// writeGroupedCountNotices prints a grouped count's as_of and any notice
// about a background job still running to stderr.
func writeGroupedCountNotices(cmd *cobra.Command, footer groupedCountFooter) {
	stderr := cmd.ErrOrStderr()
	if footer.AsOf != nil {
		fmt.Fprintf(stderr, "as_of=%s\n", *footer.AsOf)
	}
	writeSourceNotice(stderr, footer.Source)
	if footer.Sitemap != nil && !footer.Sitemap.Complete {
		fmt.Fprintln(stderr, sitemapBuildingNotice)
	}
	if !footer.Index.Complete {
		fmt.Fprintln(stderr, indexBuildingNotice)
	}
}

// runTrafficCountByPath runs traffic count --by path: it counts the pairs
// that match query per origin and path without its query.
func runTrafficCountByPath(cmd *cobra.Command, query url.Values) error {
	body, err := runControlRequest(cmd, http.MethodGet, "/traffic/count/by-path?"+query.Encode(), "counting traffic by path", nil)
	if err != nil {
		return err
	}
	if jsonOutput {
		return writeJSONBody(cmd, body)
	}
	var counts struct {
		Items []struct {
			Origin string `json:"origin"`
			Path   string `json:"path"`
			Count  int    `json:"count"`
		} `json:"items"`
		groupedCountFooter
	}
	if err := json.Unmarshal(body, &counts); err != nil {
		return fmt.Errorf("decoding traffic counts: %w", err)
	}
	table := newListTable(cmd.OutOrStdout(), "ORIGIN", "PATH", "PAIRS")
	for _, item := range counts.Items {
		path := item.Path
		if path == "" {
			path = "-"
		}
		table.row(item.Origin, path, item.Count)
	}
	if err := table.flush(); err != nil {
		return err
	}
	writeGroupedCountNotices(cmd, counts.groupedCountFooter)
	return nil
}

var trafficTypesCmd = &cobra.Command{
	Use:   "types",
	Short: "Count the pairs of each response content type",
	Long: `Count the pairs of each response content type, most first. A pair with
no content type yet counts under -. Use a type with traffic list --exclude.
--exclude-source leaves out the pairs of a source, as in traffic list.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		path := "/traffic/content-types"
		if len(trafficTypesExcludeSource) > 0 {
			path += "?" + url.Values{"exclude_source": trafficTypesExcludeSource}.Encode()
		}
		body, err := runControlRequest(cmd, http.MethodGet, path, "counting content types", nil)
		if err != nil {
			return err
		}
		if jsonOutput {
			return writeJSONBody(cmd, body)
		}
		var counts struct {
			Items []struct {
				ContentType string `json:"content_type"`
				Count       int    `json:"count"`
			} `json:"items"`
			Sitemap struct {
				Complete bool `json:"complete"`
			} `json:"sitemap"`
			Source *jobNotice `json:"source"`
		}
		if err := json.Unmarshal(body, &counts); err != nil {
			return fmt.Errorf("decoding content types: %w", err)
		}
		table := newListTable(cmd.OutOrStdout(), "CONTENT TYPE", "PAIRS")
		for _, item := range counts.Items {
			contentType := item.ContentType
			if contentType == "" {
				contentType = "-"
			}
			table.row(truncateDisplay(contentType, contentTypeDisplayLimit), item.Count)
		}
		if err := table.flush(); err != nil {
			return err
		}
		writeSourceNotice(cmd.ErrOrStderr(), counts.Source)
		if !counts.Sitemap.Complete {
			fmt.Fprintln(cmd.ErrOrStderr(), sitemapBuildingNotice)
		}
		return nil
	},
}

var trafficValidateCmd = &cobra.Command{
	Use:   "validate",
	Short: "Check a traffic or scoped message query without running it",
	Long: `Check a traffic query (with optional exclusions and sort) or a
scoped message query (--scope websocket_message or --scope stream_message)
without running it. It needs no open project. It exits 0 when valid. When not,
it prints the error with its position in the query and exits 1.`,
	Example: `  marasi traffic validate -q 'status_code >= 500 AND host = "*.example.com"'
  marasi traffic validate --order-by 'length desc' --exclude 'image/*'
  marasi traffic validate --scope websocket_message -q 'direction = "client" AND opcode = "text"'
  marasi traffic validate --scope stream_message -q 'direction = "response" AND framing = "grpc"'`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		query := url.Values{}
		if trafficValidateQuery != "" {
			query.Set("q", trafficValidateQuery)
		}
		for _, value := range trafficValidateExclude {
			query.Add("exclude", value)
		}
		for _, value := range trafficValidateExcludeSource {
			query.Add("exclude_source", value)
		}
		if trafficValidateOrderBy != "" {
			query.Set("order_by", trafficValidateOrderBy)
		}
		if cmd.Flags().Changed("scope") {
			query.Set("scope", trafficValidateScope)
		}
		if _, err := runControlRequestStatus(cmd, http.MethodGet, "/traffic/query?"+query.Encode(), "validating query", nil, http.StatusNoContent); err != nil {
			return err
		}
		if jsonOutput {
			_, err := io.WriteString(cmd.OutOrStdout(), `{"valid":true}`+"\n")
			return err
		}
		_, err := fmt.Fprintln(cmd.ErrOrStderr(), "query is valid")
		return err
	},
}

// sitemapLevelsSelection is the selection of a POST /traffic/sitemap/levels
// body.
type sitemapLevelsSelection struct {
	Query           string   `json:"query"`
	Exclusion       []string `json:"exclusion"`
	SourceExclusion []string `json:"source_exclusion,omitempty"`
	AsOf            string   `json:"as_of"`
}

// runSitemapLevels reads every --node in one POST /traffic/sitemap/levels
// call.
func runSitemapLevels(cmd *cobra.Command, limit string) error {
	asOf, err := trafficSitemapFilter.asOfID(cmd)
	if err != nil {
		return err
	}
	hasQuery := cmd.Flags().Changed("query")
	scope := trafficSitemapScope
	switch {
	case scope == "" && hasQuery:
		scope = "matching"
	case scope == "":
		scope = "all"
	case scope != "all" && scope != "matching":
		return fmt.Errorf("--scope is %q; use all or matching", scope)
	case scope == "matching" && !hasQuery:
		return errors.New("--scope matching needs -q")
	}
	nodes := trafficSitemapNodes
	if len(nodes) == 0 {
		nodes = []string{""}
	}
	if trafficSitemapCursor != "" && len(nodes) > 1 {
		return errors.New("--cursor continues one level; pass a single --node")
	}
	parsedLimit, _ := strconv.Atoi(limit) // parsePageLimit checked it
	exclusion := append([]string{}, trafficSitemapFilter.exclude...)
	sources := trafficSitemapFilter.excludeSource
	request := struct {
		Nodes           []string                `json:"nodes"`
		Scope           string                  `json:"scope"`
		Exclusion       []string                `json:"exclusion"`
		SourceExclusion []string                `json:"source_exclusion,omitempty"`
		Selection       *sitemapLevelsSelection `json:"selection,omitempty"`
		Cursors         map[string]string       `json:"cursors,omitempty"`
		Limit           int                     `json:"limit"`
	}{Nodes: nodes, Scope: scope, Exclusion: exclusion, SourceExclusion: sources, Limit: parsedLimit}
	if hasQuery {
		request.Selection = &sitemapLevelsSelection{Query: trafficSitemapFilter.query, Exclusion: exclusion, SourceExclusion: sources, AsOf: asOf}
	}
	if trafficSitemapCursor != "" {
		request.Cursors = map[string]string{nodes[0]: trafficSitemapCursor}
	}
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false) // keep >= in a query readable
	if err := encoder.Encode(request); err != nil {
		return err
	}
	body, err := runControlRequest(cmd, http.MethodPost, "/traffic/sitemap/levels", "listing sitemap levels", bytes.TrimSpace(encoded.Bytes()))
	if err != nil {
		return err
	}
	if jsonOutput {
		return writeJSONBody(cmd, body)
	}
	return writeSitemapLevelsHuman(body, cmd.OutOrStdout(), cmd.ErrOrStderr())
}

func writeSitemapLevelsHuman(body []byte, stdout, stderr io.Writer) error {
	var page struct {
		Levels []struct {
			Node  string `json:"node"`
			Items []struct {
				Name           string `json:"name"`
				Pairs          int64  `json:"pairs"`
				Errors         int64  `json:"errors"`
				HasChildren    bool   `json:"has_children"`
				Matching       *int64 `json:"matching"`
				MatchingErrors *int64 `json:"matching_errors"`
				InScope        bool   `json:"in_scope"`
			} `json:"items"`
			NextCursor *string `json:"next_cursor"`
			Missing    bool    `json:"missing"`
		} `json:"levels"`
		Sitemap struct {
			Complete bool `json:"complete"`
		} `json:"sitemap"`
		Source *jobNotice `json:"source"`
		Index  *struct {
			Complete bool `json:"complete"`
		} `json:"index"`
	}
	if err := json.Unmarshal(body, &page); err != nil {
		return fmt.Errorf("decoding sitemap levels: %w", err)
	}
	count := func(value *int64) string {
		if value == nil {
			return "-"
		}
		return strconv.FormatInt(*value, 10)
	}
	for _, level := range page.Levels {
		header := "# " + level.Node
		if level.Node == "" {
			header = "# (origins)"
		}
		if level.Missing {
			header += " (missing)"
		}
		if _, err := fmt.Fprintln(stdout, header); err != nil {
			return err
		}
		table := newListTable(stdout, "NAME", "PAIRS", "5XX", "MATCHING", "MATCHING 5XX", "SCOPE", "CHILDREN")
		for _, item := range level.Items {
			children := ""
			if item.HasChildren {
				children = "+"
			}
			status := "out"
			if item.InScope {
				status = "in"
			}
			table.row(item.Name, item.Pairs, item.Errors, count(item.Matching), count(item.MatchingErrors), status, children)
		}
		if err := table.flush(); err != nil {
			return err
		}
		if level.NextCursor != nil {
			fmt.Fprintf(stderr, "next_cursor=%s node=%s\n", *level.NextCursor, level.Node)
		}
	}
	writeSourceNotice(stderr, page.Source)
	if !page.Sitemap.Complete {
		fmt.Fprintln(stderr, sitemapBuildingNotice)
	}
	if page.Index != nil && !page.Index.Complete {
		fmt.Fprintln(stderr, indexBuildingNotice)
	}
	return nil
}

func writeSitemapHuman(body []byte, stdout, stderr io.Writer) error {
	var page struct {
		Items []struct {
			Name        string `json:"name"`
			Pairs       int64  `json:"pairs"`
			Errors      int64  `json:"errors"`
			HasChildren bool   `json:"has_children"`
		} `json:"items"`
		NextCursor *string `json:"next_cursor"`
		Sitemap    struct {
			Complete bool `json:"complete"`
		} `json:"sitemap"`
		Source *jobNotice `json:"source"`
		Index  *struct {
			Complete bool `json:"complete"`
		} `json:"index"`
	}
	if err := json.Unmarshal(body, &page); err != nil {
		return fmt.Errorf("decoding sitemap: %w", err)
	}
	table := newListTable(stdout, "NAME", "PAIRS", "5XX", "CHILDREN")
	for _, item := range page.Items {
		children := ""
		if item.HasChildren {
			children = "+"
		}
		table.row(item.Name, item.Pairs, item.Errors, children)
	}
	if err := table.flush(); err != nil {
		return err
	}
	if page.NextCursor != nil {
		fmt.Fprintf(stderr, "next_cursor=%s\n", *page.NextCursor)
	}
	writeSourceNotice(stderr, page.Source)
	if !page.Sitemap.Complete {
		fmt.Fprintln(stderr, sitemapBuildingNotice)
	}
	if page.Index != nil && !page.Index.Complete {
		fmt.Fprintln(stderr, indexBuildingNotice)
	}
	return nil
}
