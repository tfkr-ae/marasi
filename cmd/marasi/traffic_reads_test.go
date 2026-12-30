package main

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestTrafficReadCommands(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	sitemapBody := `{"items":[{"name":"https://a.test","segment":"https://a.test","pairs":12,"errors":1,"has_children":true},{"name":"http://b.test:8080","segment":"http://b.test:8080","pairs":3,"errors":0,"has_children":false}],"next_cursor":"opaque","sitemap":{"complete":false},"index":{"complete":false}}` + "\n"
	for _, test := range []struct {
		name   string
		args   []string
		status int
		body   string
		path   string
		query  url.Values
		stdout string
		stderr string
		json   string
	}{
		{
			name: "sitemap origins", args: []string{"traffic", "sitemap"},
			status: http.StatusOK, body: sitemapBody, path: "/traffic/sitemap", query: url.Values{"limit": {"100"}},
			stdout: "NAME                PAIRS  5XX  CHILDREN\n" +
				"https://a.test      12     1    +\n" +
				"http://b.test:8080  3      0    \n" +
				"NAME                PAIRS  5XX  CHILDREN\n",
			stderr: "next_cursor=opaque\nnotice: the sitemap is still building; counts may be incomplete\nnotice: the traffic index is still building; text results may be incomplete\n",
		},
		{
			name: "sitemap node in query mode", args: []string{"traffic", "sitemap", "--node", "https://a.test", "-q", "status_code >= 500", "--as-of", bulkAsOf, "--exclude", "image/*", "--limit", "5", "--cursor", "opaque"},
			status: http.StatusOK, body: `{"items":[],"next_cursor":null,"sitemap":{"complete":true}}`, path: "/traffic/sitemap",
			query: url.Values{"node": {"https://a.test"}, "q": {"status_code >= 500"}, "as_of": {bulkAsOf}, "exclude": {"image/*"}, "limit": {"5"}, "cursor": {"opaque"}},
		},
		{
			name: "count", args: []string{"traffic", "count", "-q", "host = \"a.test\"", "--exclude", "font/*", "--as-of", bulkAsOf, "--after", bulkIDA},
			status: http.StatusOK, body: `{"count":7,"capped":false,"index":{"complete":true}}`, path: "/traffic/count",
			query:  url.Values{"q": {"host = \"a.test\""}, "exclude": {"font/*"}, "as_of": {bulkAsOf}, "after": {bulkIDA}},
			stdout: "7\n",
		},
		{
			name: "count without sources while they are recorded", args: []string{"traffic", "count", "--exclude-source", "armory", "--exclude-source", "launchpad"},
			status: http.StatusOK, body: `{"count":7,"capped":false,"index":{"complete":true},"source":{"complete":false}}`, path: "/traffic/count",
			query:  url.Values{"exclude_source": {"armory", "launchpad"}},
			stdout: "7\n", stderr: sourceBuildingNotice + "\n",
		},
		{
			name: "sitemap without a source", args: []string{"traffic", "sitemap", "--exclude-source", "armory"},
			status: http.StatusOK, body: `{"items":[],"next_cursor":null,"sitemap":{"complete":true},"source":{"complete":true}}`, path: "/traffic/sitemap",
			query: url.Values{"limit": {"100"}, "exclude_source": {"armory"}},
		},
		{
			name: "types without a source", args: []string{"traffic", "types", "--exclude-source", "armory"},
			status: http.StatusOK, body: `{"items":[],"sitemap":{"complete":true},"source":{"complete":true}}`, path: "/traffic/content-types",
			query: url.Values{"exclude_source": {"armory"}},
		},
		{
			name: "validate a source exclusion", args: []string{"traffic", "validate", "--exclude-source", "armory"},
			status: http.StatusNoContent, path: "/traffic/query", query: url.Values{"exclude_source": {"armory"}},
			stderr: "query is valid\n", json: `{"valid":true}` + "\n",
		},
		{
			name: "list without a source", args: []string{"traffic", "list", "--exclude-source", "armory"},
			status: http.StatusOK, body: `{"items":[],"next_cursor":null,"prev_cursor":null,"as_of":null,"index":{"complete":true},"source":{"complete":false}}`, path: "/traffic",
			query: url.Values{"limit": {"200"}, "exclude_source": {"armory"}}, stderr: sourceBuildingNotice + "\n",
		},
		{
			name: "count capped while indexing", args: []string{"traffic", "count"},
			status: http.StatusOK, body: `{"count":100000,"capped":true,"index":{"complete":false}}`, path: "/traffic/count", query: url.Values{},
			stdout: "100000+\n", stderr: "notice: the traffic index is still building; text results may be incomplete\n",
		},
		{
			name: "count by status code", args: []string{"traffic", "count", "--by", "status_code", "-q", "host = \"a.test\"", "--exclude", "font/*", "--as-of", bulkAsOf},
			status: http.StatusOK, body: `{"items":[{"value":"404","count":3},{"value":"","count":1}],"as_of":"` + bulkAsOf + `","index":{"complete":true}}`, path: "/traffic/count/by-field",
			query:  url.Values{"field": {"status_code"}, "q": {"host = \"a.test\""}, "exclude": {"font/*"}, "as_of": {bulkAsOf}},
			stdout: "STATUS CODE  PAIRS\n404          3\n-            1\nSTATUS CODE  PAIRS\n", stderr: "as_of=" + bulkAsOf + "\n",
		},
		{
			name: "count by length while indexing", args: []string{"traffic", "count", "--by", "length"},
			status: http.StatusOK, body: `{"items":[{"value":"1024","count":2}],"as_of":"` + bulkAsOf + `","index":{"complete":false},"sitemap":{"complete":false}}`, path: "/traffic/count/by-field",
			query:  url.Values{"field": {"length"}},
			stdout: "LENGTH  PAIRS\n1024    2\nLENGTH  PAIRS\n",
			stderr: "as_of=" + bulkAsOf + "\n" + sitemapBuildingNotice + "\n" + indexBuildingNotice + "\n",
		},
		{
			name: "count by grpc status", args: []string{"traffic", "count", "--by", "grpc_status", "-q", "metadata.armory_run_id = \"r\""},
			status: http.StatusOK, body: `{"items":[{"value":"3","count":2},{"value":"0","count":1},{"value":"","count":1}],"as_of":"` + bulkAsOf + `","index":{"complete":true}}`, path: "/traffic/count/by-field",
			query:  url.Values{"field": {"grpc_status"}, "q": {"metadata.armory_run_id = \"r\""}},
			stdout: "GRPC STATUS  PAIRS\n3            2\n0            1\n-            1\nGRPC STATUS  PAIRS\n", stderr: "as_of=" + bulkAsOf + "\n",
		},
		{
			name: "count by field with no pairs", args: []string{"traffic", "count", "--by", "length"},
			status: http.StatusOK, body: `{"items":[],"as_of":null,"index":{"complete":true}}`, path: "/traffic/count/by-field",
			query: url.Values{"field": {"length"}},
		},
		{
			name: "count by path", args: []string{"traffic", "count", "--by", "path", "-q", "request_framing = \"grpc\"", "--exclude", "font/*", "--as-of", bulkAsOf},
			status: http.StatusOK, body: `{"items":[{"origin":"https://a.test","path":"/chat.v1.Chat/Send","count":3},{"origin":"http://b.test:8080","path":"","count":1}],"as_of":"` + bulkAsOf + `","index":{"complete":true}}`, path: "/traffic/count/by-path",
			query:  url.Values{"q": {"request_framing = \"grpc\""}, "exclude": {"font/*"}, "as_of": {bulkAsOf}},
			stdout: "ORIGIN              PATH                PAIRS\nhttps://a.test      /chat.v1.Chat/Send  3\nhttp://b.test:8080  -                   1\nORIGIN              PATH                PAIRS\n",
			stderr: "as_of=" + bulkAsOf + "\n",
		},
		{
			name: "count by path with no pairs", args: []string{"traffic", "count", "--by", "path"},
			status: http.StatusOK, body: `{"items":[],"as_of":null,"index":{"complete":true}}`, path: "/traffic/count/by-path",
			query: url.Values{},
		},
		{
			name: "types", args: []string{"traffic", "types"},
			status: http.StatusOK, body: `{"items":[{"content_type":"text/html","count":4},{"content_type":"","count":1}],"sitemap":{"complete":false}}`, path: "/traffic/content-types", query: url.Values{},
			stdout: "CONTENT TYPE  PAIRS\ntext/html     4\n-             1\nCONTENT TYPE  PAIRS\n", stderr: "notice: the sitemap is still building; counts may be incomplete\n",
		},
		{
			name: "validate", args: []string{"traffic", "validate", "-q", "status_code >= 500", "--exclude", "image/*", "--order-by", "length desc"},
			status: http.StatusNoContent, path: "/traffic/query",
			query:  url.Values{"q": {"status_code >= 500"}, "exclude": {"image/*"}, "order_by": {"length desc"}},
			stderr: "query is valid\n", json: `{"valid":true}` + "\n",
		},
		{
			name: "validate websocket_message scope", args: []string{"traffic", "validate", "--scope", "websocket_message", "-q", `opcode = "text"`},
			status: http.StatusNoContent, path: "/traffic/query",
			query:  url.Values{"scope": {"websocket_message"}, "q": {`opcode = "text"`}},
			stderr: "query is valid\n", json: `{"valid":true}` + "\n",
		},
		{
			name: "validate stream_message scope", args: []string{"traffic", "validate", "--scope", "stream_message", "-q", `framing = "grpc" AND flags:*`},
			status: http.StatusNoContent, path: "/traffic/query",
			query:  url.Values{"scope": {"stream_message"}, "q": {`framing = "grpc" AND flags:*`}},
			stderr: "query is valid\n", json: `{"valid":true}` + "\n",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			configDir := serviceConfigDir(t)
			sent := startCannedControlAPI(t, configDir, "work", test.status, test.body)
			args := append([]string{"--config-dir", configDir, "--instance", "work"}, test.args...)
			stdout, stderr, err := runMarasi(binary, args...)
			got := sent.snapshot()
			if err != nil || stdout != test.stdout || stderr != test.stderr {
				t.Fatalf("\nwanted:\nstdout %q, stderr %q\ngot:\nstdout %q, stderr %q, error %v", test.stdout, test.stderr, stdout, stderr, err)
			}
			gotQuery, _ := url.ParseQuery(got.RawQuery)
			if got.Method != http.MethodGet || got.Path != test.path || gotQuery.Encode() != test.query.Encode() {
				t.Fatalf("\nwanted:\nGET %s?%s\ngot:\n%s %s?%s", test.path, test.query.Encode(), got.Method, got.Path, got.RawQuery)
			}

			stdout, stderr, err = runMarasi(binary, append(args, "--json")...)
			want := test.body
			if test.json != "" {
				want = test.json
			}
			if err != nil || stdout != want || stderr != "" {
				t.Fatalf("\nwanted:\nstdout %q\ngot:\nstdout %q, stderr %q, error %v", want, stdout, stderr, err)
			}
		})
	}
}

func TestTrafficSitemapLevels(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	body := `{"levels":[` +
		`{"node":"","items":[{"name":"https://a.test","segment":"https://a.test","pairs":12,"errors":1,"has_children":true,"matching":3,"matching_errors":1,"in_scope":true}],"next_cursor":"opaque","missing":false},` +
		`{"node":"https://a.test/api","items":[{"name":"https://a.test/api/v2","segment":"v2","pairs":7,"errors":0,"has_children":false,"matching":null,"matching_errors":null,"in_scope":false}],"next_cursor":null,"missing":false},` +
		`{"node":"https://gone.test","items":[],"next_cursor":null,"missing":true}` +
		`],"sitemap":{"complete":false}}` + "\n"
	for _, test := range []struct {
		name string
		args []string
		sent string
	}{
		{
			name: "matching levels",
			args: []string{"--node", "", "--node", "https://a.test/api", "--node", "https://gone.test", "-q", "status_code >= 500", "--as-of", bulkAsOf, "--exclude", "image/*", "--limit", "5"},
			sent: `{"nodes":["","https://a.test/api","https://gone.test"],"scope":"matching","exclusion":["image/*"],` +
				`"selection":{"query":"status_code >= 500","exclusion":["image/*"],"as_of":"` + bulkAsOf + `"},"limit":5}`,
		},
		{
			name: "all levels with matching counts",
			args: []string{"--node", "", "--node", "https://a.test/api", "--scope", "all", "-q", "status_code >= 500", "--as-of", bulkAsOf},
			sent: `{"nodes":["","https://a.test/api"],"scope":"all","exclusion":[],` +
				`"selection":{"query":"status_code >= 500","exclusion":[],"as_of":"` + bulkAsOf + `"},"limit":100}`,
		},
		{
			name: "levels without a source",
			args: []string{"--node", "", "--node", "https://a.test/api", "-q", "", "--as-of", bulkAsOf, "--exclude-source", "armory"},
			sent: `{"nodes":["","https://a.test/api"],"scope":"matching","exclusion":[],"source_exclusion":["armory"],` +
				`"selection":{"query":"","exclusion":[],"source_exclusion":["armory"],"as_of":"` + bulkAsOf + `"},"limit":100}`,
		},
		{
			name: "all levels",
			args: []string{"--node", "https://a.test", "--node", "https://a.test/api"},
			sent: `{"nodes":["https://a.test","https://a.test/api"],"scope":"all","exclusion":[],"limit":100}`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			configDir := serviceConfigDir(t)
			sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, body)
			args := append([]string{"--config-dir", configDir, "--instance", "work", "traffic", "sitemap"}, test.args...)
			stdout, stderr, err := runMarasi(binary, args...)
			wantStdout := "# (origins)\n" +
				"NAME            PAIRS  5XX  MATCHING  MATCHING 5XX  SCOPE  CHILDREN\n" +
				"https://a.test  12     1    3         1             in     +\n" +
				"NAME            PAIRS  5XX  MATCHING  MATCHING 5XX  SCOPE  CHILDREN\n" +
				"# https://a.test/api\n" +
				"NAME                   PAIRS  5XX  MATCHING  MATCHING 5XX  SCOPE  CHILDREN\n" +
				"https://a.test/api/v2  7      0    -         -             out    \n" +
				"NAME                   PAIRS  5XX  MATCHING  MATCHING 5XX  SCOPE  CHILDREN\n" +
				"# https://gone.test (missing)\n"
			wantStderr := "next_cursor=opaque node=\nnotice: the sitemap is still building; counts may be incomplete\n"
			if err != nil || stdout != wantStdout || stderr != wantStderr {
				t.Fatalf("\nwanted:\nstdout %q, stderr %q\ngot:\nstdout %q, stderr %q, error %v", wantStdout, wantStderr, stdout, stderr, err)
			}
			got := sent.snapshot()
			if got.Method != http.MethodPost || got.Path != "/traffic/sitemap/levels" || got.Body != test.sent {
				t.Fatalf("\nwanted:\nPOST /traffic/sitemap/levels %s\ngot:\n%s %s %s", test.sent, got.Method, got.Path, got.Body)
			}
			stdout, stderr, err = runMarasi(binary, append(args, "--json")...)
			if err != nil || stdout != body || stderr != "" {
				t.Fatalf("\nwanted:\nstdout %q\ngot:\nstdout %q, stderr %q, error %v", body, stdout, stderr, err)
			}
		})
	}

	t.Run("should reject a levels read it cannot send", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, body)
		for _, args := range [][]string{
			{"--node", "a", "--node", "b", "--cursor", "opaque"},
			{"--node", "a", "--node", "b", "--scope", "matching"},
			{"--node", "a", "--node", "b", "--scope", "some"},
			{"--node", "a", "--node", "b", "-q", "a"},
		} {
			commandArgs := append([]string{"--config-dir", configDir, "--instance", "work", "traffic", "sitemap"}, args...)
			if stdout, stderr, err := runMarasi(binary, commandArgs...); err == nil || stdout != "" {
				t.Fatalf("\nwanted:\nusage error for %v\ngot:\nstdout %q, stderr %q", args, stdout, stderr)
			}
			if got := sent.snapshot(); got.Method != "" {
				t.Fatalf("\nwanted:\nno request for %v\ngot:\n%s %s", args, got.Method, got.Path)
			}
		}
	})
}

func TestTrafficValidateRejectsInvalidQuery(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	configDir := serviceConfigDir(t)
	startCannedControlAPI(t, configDir, "work", http.StatusBadRequest, `{"error":"invalid_query","message":"unknown field \"hots\"","position":1}`)
	args := []string{"--config-dir", configDir, "--instance", "work", "traffic", "validate", "-q", `hots = "a"`}
	stdout, stderr, err := runMarasi(binary, args...)
	want := `validating query: invalid_query: unknown field "hots" at position 1`
	if err == nil || stdout != "" || !strings.Contains(stderr, want) {
		t.Fatalf("\nwanted:\nexit 1 with %q\ngot:\nstdout %q, stderr %q, error %v", want, stdout, stderr, err)
	}
	stdout, stderr, err = runMarasi(binary, append(args, "--json")...)
	assertJSONCommandError(t, stdout, stderr, err, want)
}

func TestTrafficReadUsage(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	configDir := serviceConfigDir(t)
	sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, `{}`)
	for _, args := range [][]string{
		{"traffic", "sitemap", "-q", "a"},
		{"traffic", "sitemap", "--as-of", bulkAsOf},
		{"traffic", "sitemap", "--limit", "0"},
		{"traffic", "sitemap", "extra"},
		{"traffic", "count", "--as-of", "junk"},
		{"traffic", "count", "--after", "junk"},
		{"traffic", "count", "--as-of", ""},
		{"traffic", "count", "--after", ""},
		{"traffic", "count", "--by", "host"},
		{"traffic", "count", "--by", ""},
		{"traffic", "count", "--by", "status_code", "--after", bulkIDA},
		{"traffic", "count", "--by", "path", "--after", bulkIDA},
		{"traffic", "count", "--by", "path", "--matched-in", "note"},
		{"traffic", "sitemap", "-q", "a", "--as-of", ""},
		{"traffic", "types", "extra"},
		{"traffic", "validate", "extra"},
	} {
		commandArgs := append([]string{"--config-dir", configDir, "--instance", "work"}, args...)
		if stdout, stderr, err := runMarasi(binary, commandArgs...); err == nil || stdout != "" {
			t.Fatalf("\nwanted:\nusage error for %v\ngot:\nstdout %q, stderr %q", args, stdout, stderr)
		}
		if got := sent.snapshot(); got.Method != "" {
			t.Fatalf("\nwanted:\nno request for %v\ngot:\n%s %s", args, got.Method, got.Path)
		}
	}
}

func TestTrafficCountChecksAsOfBeforeAfter(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	for range 5 {
		assertUsageErrorsBeforeRequest(t, binary, []usageCase{
			{args: []string{"traffic", "count", "--after", "junk-b", "--as-of", "junk-a"}, want: `invalid uuid "junk-a"`},
			{args: []string{"traffic", "count", "--as-of", ""}, want: "--as-of is empty"},
		})
	}
}
