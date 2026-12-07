package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/fleet"
)

func TestCodexWristAnswersKeepNativeQuestionIDs(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	run := fleet.ControlRun{ID: "test-run", ControlTarget: fleet.ControlTarget{NativeID: "native-thread"}}
	var offer fleet.ControlUpdate
	states := []string{}
	client := controlClient{cfg: config{Host: "https://hub.example.test"}, http: &http.Client{Transport: fixtureTransport(func(r *http.Request) (*http.Response, error) {
		body := ""
		code := 204
		if r.Method == "POST" {
			var in fleet.ControlUpdate
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				return nil, err
			}
			states = append(states, in.State)
			if in.State == "waiting" {
				offer = in
			}
		} else {
			if r.URL.Query().Get("id") != offer.Approval || offer.Question == nil {
				return nil, fmt.Errorf("wrong request")
			}
			reply := "first option"
			if offer.Question.ID == "free" {
				reply = "My exact voice reply."
			}
			raw, _ := json.Marshal(fleet.ControlApproval{ID: offer.Approval, Run: run.ID, State: "decided", Decision: "answer", Answer: reply})
			body = string(raw)
			code = 200
		}
		return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}}
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	messages := make(chan codexControlMessage, 4)
	messages <- codexControlMessage{ID: json.RawMessage(`"req-native"`), Method: "item/tool/requestUserInput", Params: json.RawMessage(`{"threadId":"native-thread","turnId":"turn","questions":[{"id":"pick","question":"Select","options":[{"label":"first option","description":"option"}]},{"id":"free","question":"What next?","isOther":true}]}`)}
	finished := make(chan error, 1)
	go func() {
		finished <- waitCodexTurn(ctx, client, run, "turn", json.NewEncoder(writer), nil, messages)
		writer.Close()
	}()
	var response struct {
		ID     string
		Result struct {
			Answers map[string]struct{ Answers []string }
		}
	}
	require.NoError(t, json.NewDecoder(reader).Decode(&response))
	require.Equal(t, "req-native", response.ID)
	require.Equal(t, []string{"first option"}, response.Result.Answers["pick"].Answers)
	require.Equal(t, []string{"My exact voice reply."}, response.Result.Answers["free"].Answers)
	messages <- codexControlMessage{Method: "serverRequest/resolved", Params: json.RawMessage(`{"threadId":"native-thread","requestId":"req-native"}`)}
	messages <- codexControlMessage{Method: "turn/completed", Params: json.RawMessage(`{"threadId":"native-thread","turn":{"id":"turn","status":"completed"}}`)}
	require.NoError(t, <-finished)
	require.Equal(t, []string{"waiting", "returned", "waiting", "resolved"}, states)
}
