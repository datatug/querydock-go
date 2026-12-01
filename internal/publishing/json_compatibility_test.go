package publishing

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/datatug/querydock-go/internal/snapshot"
)

type jsonWireWriter struct {
	header   http.Header
	statuses []int
	calls    []string
	accepted bytes.Buffer
	short    bool
	err      error
}

func (w *jsonWireWriter) Header() http.Header    { return w.header }
func (w *jsonWireWriter) WriteHeader(status int) { w.statuses = append(w.statuses, status) }
func (w *jsonWireWriter) Write(p []byte) (int, error) {
	w.calls = append(w.calls, string(p))
	n := len(p)
	if w.short {
		n /= 2
	}
	w.accepted.Write(p[:n])
	return n, w.err
}

type wireCustom struct{ Visible string }

func (*wireCustom) MarshalJSON() ([]byte, error) { return []byte(`{"z":"<>&","a":null}`), nil }

func legacyRespond(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func TestResponseJSONLegacyWireCompatibility(t *testing.T) {
	t.Parallel()
	var nilCustom *wireCustom
	values := map[string]any{
		"nil": nil, "nil map": map[string]any(nil), "empty map": map[string]any{},
		"nil custom": nilCustom, "custom": &wireCustom{},
		"nonaddressable custom": map[string]any{"value": wireCustom{Visible: "legacy"}},
		"optional": struct {
			Zero int   `json:"zero,omitempty"`
			Flag bool  `json:"flag,omitempty"`
			Nil  []any `json:"nil"`
		}{},
		"raw numbers and text": map[string]any{
			"raw": json.RawMessage(`{"b":9007199254740993,"a":"<>&"}`),
			"z":   []any{json.Number("9007199254740993"), uint64(math.MaxUint64), math.Copysign(0, -1)},
			"a":   "<tag>&\u2028\u2029雪\xff", "empty": []string{}, "nil": []string(nil),
		},
		"marshal failure": make(chan int), "invalid raw": json.RawMessage(`{`), "NaN": math.NaN(),
	}
	failure := errors.New("offline writer error")
	for name, value := range values {
		for _, mode := range []struct {
			name  string
			short bool
			err   error
		}{
			{name: "success"}, {name: "error", err: failure}, {name: "partial error", short: true, err: failure}, {name: "short write", short: true},
		} {
			t.Run(name+"/"+mode.name, func(t *testing.T) {
				t.Parallel()
				newWriter := func() *jsonWireWriter {
					return &jsonWireWriter{header: make(http.Header), short: mode.short, err: mode.err}
				}
				want, got := newWriter(), newWriter()
				legacyRespond(want, http.StatusCreated, value)
				respond(got, http.StatusCreated, value)
				if !reflect.DeepEqual(got.header, want.header) || !reflect.DeepEqual(got.statuses, want.statuses) || !reflect.DeepEqual(got.calls, want.calls) || got.accepted.String() != want.accepted.String() {
					t.Fatalf("response framing/bytes changed: got %#v %q want %#v %q", got, got.accepted.String(), want, want.accepted.String())
				}
			})
		}
	}
}

func TestMutationJSONBoundaryLegacyCompatibility(t *testing.T) {
	t.Parallel()
	for _, variant := range []string{"ordinary", "pretty", "exact limit", "over limit", "trailing value", "duplicate", "case alias", "wrong scalar", "null revision", "overflow revision", "invalid UTF8"} {
		t.Run(variant, func(t *testing.T) {
			t.Parallel()
			deps, db, input := setup(t)
			source := body(t, input)
			status, code := http.StatusOK, ""
			switch variant {
			case "pretty":
				var pretty bytes.Buffer
				if err := json.Indent(&pretty, []byte(source), "", "  "); err != nil {
					t.Fatal(err)
				}
				source = pretty.String()
			case "exact limit":
				source += strings.Repeat(" ", snapshot.MaxBytes-len(source))
			case "over limit":
				source += strings.Repeat(" ", snapshot.MaxBytes-len(source)+1)
				status, code = 413, "body_too_large"
			case "trailing value":
				source += " {}"
				status, code = 400, "invalid_json"
			case "duplicate":
				source = source[:len(source)-1] + `,"digest":"` + input["digest"].(string) + `"}`
				status, code = 400, "invalid_json"
			case "case alias":
				source = strings.Replace(source, `"digest"`, `"DIGEST"`, 1)
				status, code = 400, "invalid_request"
			case "wrong scalar":
				input["digest"] = 1
				source = body(t, input)
				status, code = 400, "invalid_request"
			case "null revision":
				input["expectedRevision"] = nil
				source = body(t, input)
				status, code = 400, "invalid_revision"
			case "overflow revision":
				source = source[:len(source)-1] + `,"expectedRevision":18446744073709551616}`
				status, code = 400, "invalid_request"
			case "invalid UTF8":
				source = strings.Replace(source, "retry-key", "retry-\xff", 1)
				status, code = 400, "invalid_json"
			}
			w := request(Handler(deps), "POST", "/api/querydock/fiddles", source, "Bearer verified", "application/json")
			expect(t, w, status, code)
			if status != 200 {
				if len(db.writes) != 0 {
					t.Fatal("rejected JSON reached storage")
				}
				var want bytes.Buffer
				if err := json.NewEncoder(&want).Encode(errorBody{Error: errorDetail{Code: code}}); err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(w.Body.Bytes(), want.Bytes()) {
					t.Fatalf("error bytes changed: %q, want %q", w.Body.Bytes(), want.Bytes())
				}
				return
			}
			if len(db.writes) != 1 || db.writes[0].Snapshot != fixture(t) || db.writes[0].OwnerUID != "verified-owner" {
				t.Fatalf("mutation changed: %#v", db.writes)
			}
			receipt := db.receipt
			receipt.CanonicalURL = "https://querydock.run/sql/" + fiddleID + "/1"
			var want bytes.Buffer
			if err := json.NewEncoder(&want).Encode(receipt); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(w.Body.Bytes(), want.Bytes()) {
				t.Fatalf("receipt bytes changed: %q, want %q", w.Body.Bytes(), want.Bytes())
			}
		})
	}
}
