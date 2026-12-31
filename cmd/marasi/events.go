package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"github.com/spf13/cobra"
)

func init() {
	eventsCmd.Flags().StringVar(&eventsLastEventID, "last-event-id", "", "resume after the event with this id, replaying the events missed since")
	eventsCmd.Flags().StringVar(&eventsWebSocketPayloadPrefix, "websocket-payload-prefix", "", "cap websocket.message event payloads to at most N leading bytes (0 to 65536); omit for full payloads")
	rootCmd.AddCommand(eventsCmd)
}

// eventsLastEventID is the --last-event-id value.
var eventsLastEventID string

// eventsWebSocketPayloadPrefix is the --websocket-payload-prefix value.
var eventsWebSocketPayloadPrefix string

var eventsCmd = &cobra.Command{
	Use:   "events",
	Short: "Subscribe to service instance events",
	Long: "Subscribe to service instance events.\n\n" +
		"Human mode writes : connected to stderr and prints each named event as \"name id data\" on stdout, with - when an event has no id. With --json, stdout is NDJSON {\"event\",\"id\",\"data\"} (without \"id\" when absent) and stderr has no : connected line.\n\n" +
		"A fresh subscription (without --last-event-id) starts with stream.connected carrying the current event id so a disconnect during a quiet spell can still resume. A --last-event-id that cannot be resumed from starts with stream.reset (reason expired, restarted or invalid) carrying the current event id. A subscriber that falls behind receives stream.dropped without an id before the stream closes.",
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		streamConnected = false
		var wsPrefix string
		if cmd.Flags().Changed("websocket-payload-prefix") {
			n, err := strconv.Atoi(strings.TrimSpace(eventsWebSocketPayloadPrefix))
			if err != nil || n < 0 || n > 65536 {
				return fmt.Errorf("events --websocket-payload-prefix must be an integer from 0 to 65536, not %q", eventsWebSocketPayloadPrefix)
			}
			wsPrefix = strconv.Itoa(n)
		}
		ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer cancel()

		return printEvents(ctx, endpoint, eventsLastEventID, wsPrefix, jsonOutput, cmd.OutOrStdout(), cmd.ErrOrStderr())
	},
}

var streamConnected bool

// printEvents subscribes to the instance and prints named events until the
// connection closes. A non-empty lastEventID resumes after that event. A
// non-empty wsPayloadPrefix caps websocket.message payloads to that prefix.
func printEvents(ctx context.Context, target instanceEndpoint, lastEventID, wsPayloadPrefix string, asJSON bool, stdout, stderr io.Writer) error {
	client := target.client()
	defer client.Close()
	eventsURL := "http://marasi/events"
	if wsPayloadPrefix != "" {
		eventsURL += "?" + url.Values{"websocket_payload_prefix": {wsPayloadPrefix}}.Encode()
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, eventsURL, nil)
	if err != nil {
		return fmt.Errorf("creating events request: %w", err)
	}
	if lastEventID != "" {
		request.Header.Set("Last-Event-ID", lastEventID)
	}
	response, err := client.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return target.unreachable(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("subscribing to events: %s", response.Status)
	}

	connected := false
	var writeErr error
	err = readEventFrames(bufio.NewReader(response.Body), func(line string) error {
		if line != ": connected" {
			return nil
		}
		connected = true
		streamConnected = true
		if asJSON {
			return nil
		}
		_, writeErr = fmt.Fprintln(stderr, ": connected")
		return writeErr
	}, func(frame eventFrame) error {
		if !connected {
			return nil
		}
		writeErr = writeEvent(stdout, frame.id, frame.name, frame.data, asJSON)
		return writeErr
	})
	if writeErr != nil {
		return writeErr
	}
	if connected && (err == io.EOF || ctx.Err() != nil) {
		return nil
	}
	if err != io.EOF {
		return fmt.Errorf("reading events: %w", err)
	}
	return fmt.Errorf("instance %s closed the event subscription before connecting", target.label)
}

// eventFrame is one named event from GET /events.
type eventFrame struct {
	id   string // the frame's id line, or "" for an event without one
	name string
	data string
}

// readEventFrames reads a GET /events stream, calling comment with each
// comment line and frame with each complete named event, until the stream
// ends or a callback fails. It returns what ended it: the read error
// (io.EOF at the end of the stream) or the callback's error.
func readEventFrames(reader *bufio.Reader, comment func(string) error, frame func(eventFrame) error) error {
	id, name, data := "", "", ""
	for {
		line, err := reader.ReadString('\n')
		if len(line) == 0 && err != nil {
			return err
		}
		line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
		switch {
		case strings.HasPrefix(line, ":"):
			if comment != nil {
				if err := comment(line); err != nil {
					return err
				}
			}
		case strings.HasPrefix(line, "id:"):
			id = strings.TrimPrefix(strings.TrimPrefix(line, "id:"), " ")
		case strings.HasPrefix(line, "event:"):
			name = strings.TrimPrefix(strings.TrimPrefix(line, "event:"), " ")
		case strings.HasPrefix(line, "data:"):
			data = strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " ")
		case line == "" && err == nil:
			if name != "" && frame != nil {
				if err := frame(eventFrame{id: id, name: name, data: data}); err != nil {
					return err
				}
			}
			id, name, data = "", "", ""
		}
		if err != nil {
			return err
		}
	}
}

// writeEvent prints one event: "name id data" for people, with "-" for an
// event without an id, or {"event","id","data"} as JSON, without "id" then.
func writeEvent(writer io.Writer, id, name, data string, asJSON bool) error {
	if asJSON {
		encodedName, err := json.Marshal(name)
		if err != nil {
			return err
		}
		line := append([]byte(`{"event":`), encodedName...)
		if id != "" {
			encodedID, err := json.Marshal(id)
			if err != nil {
				return err
			}
			line = append(line, `,"id":`...)
			line = append(line, encodedID...)
		}
		line = append(line, `,"data":`...)
		line = append(line, data...)
		line = append(line, '}', '\n')
		_, err = writer.Write(line)
		return err
	}
	_, err := fmt.Fprintf(writer, "%s %s %s\n", name, cmp.Or(id, "-"), data)
	return err
}
