package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"
	recordproto "github.com/ashep/ujds/sdk/proto/ujds/record/v1"
	recordconnect "github.com/ashep/ujds/sdk/proto/ujds/record/v1/v1connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubRecordService struct {
	recordconnect.UnimplementedRecordServiceHandler
	findResp *recordproto.FindResponse
	getResp  *recordproto.GetResponse
}

func (s *stubRecordService) Find(
	_ context.Context,
	_ *connect.Request[recordproto.FindRequest],
) (*connect.Response[recordproto.FindResponse], error) {
	return connect.NewResponse(s.findResp), nil
}

func (s *stubRecordService) Get(
	_ context.Context,
	_ *connect.Request[recordproto.GetRequest],
) (*connect.Response[recordproto.GetResponse], error) {
	return connect.NewResponse(s.getResp), nil
}

func postJSON(t *testing.T, url, payload string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, url, strings.NewReader(payload))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")

	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, res.Body.Close())
	}()

	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	return res, body
}

func TestRecordFindJSONAlwaysIncludesRecordsAndCursor(t *testing.T) {
	tests := []struct {
		name    string
		payload string
		resp    *recordproto.FindResponse
		want    string
	}{
		{
			name:    "zero-value response emits cursor and records",
			payload: `{"index":"books"}`,
			resp:    &recordproto.FindResponse{},
			want:    `{"cursor":"0","records":[]}`,
		},
		{
			name:    "empty response emits cursor and records",
			payload: `{"index":"books"}`,
			resp:    &recordproto.FindResponse{Cursor: 0, Records: []*recordproto.Record{}},
			want:    `{"cursor":"0","records":[]}`,
		},
		{
			name:    "unknown request field is discarded",
			payload: `{"index":"books","futureField":"ignored"}`,
			resp:    &recordproto.FindResponse{},
			want:    `{"cursor":"0","records":[]}`,
		},
		{
			name:    "non-empty response with zero cursor emits cursor",
			payload: `{"index":"books"}`,
			resp: &recordproto.FindResponse{
				Cursor: 0,
				Records: []*recordproto.Record{
					{Id: "r1", Rev: 1, Index: "books", Data: "{}"},
				},
			},
			want: `{"cursor":"0","records":[{"id":"r1","rev":"1","index":"books","createdAt":"0","updatedAt":"0","touchedAt":"0","data":"{}"}]}`,
		},
		{
			name:    "non-empty response with cursor emits cursor and records",
			payload: `{"index":"books"}`,
			resp: &recordproto.FindResponse{
				Cursor: 42,
				Records: []*recordproto.Record{
					{Id: "r2", Rev: 2, Index: "books", Data: `{"a":1}`},
				},
			},
			want: `{"cursor":"42","records":[{"id":"r2","rev":"2","index":"books","createdAt":"0","updatedAt":"0","touchedAt":"0","data":"{\"a\":1}"}]}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path, handler := newRecordServiceHandler(&stubRecordService{findResp: tc.resp})
			mux := http.NewServeMux()
			mux.Handle(path, handler)
			srv := httptest.NewServer(mux)
			defer srv.Close()

			res, body := postJSON(t, srv.URL+recordconnect.RecordServiceFindProcedure, tc.payload)
			require.Equal(t, http.StatusOK, res.StatusCode, string(body))

			var raw map[string]any
			require.NoError(t, json.Unmarshal(body, &raw))
			assert.Contains(t, raw, "cursor")
			assert.Contains(t, raw, "records")
			assert.JSONEq(t, tc.want, string(body))
		})
	}
}

func TestRecordFindJSONRejectsEmptyPayload(t *testing.T) {
	path, handler := newRecordServiceHandler(&stubRecordService{findResp: &recordproto.FindResponse{}})
	mux := http.NewServeMux()
	mux.Handle(path, handler)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	res, body := postJSON(t, srv.URL+recordconnect.RecordServiceFindProcedure, "")
	assert.Equal(t, http.StatusBadRequest, res.StatusCode)
	assert.Contains(t, string(body), "zero-length payload is not a valid JSON object")
}

func TestRecordGetJSONOmitsUnsetRecordMessage(t *testing.T) {
	path, handler := newRecordServiceHandler(&stubRecordService{getResp: &recordproto.GetResponse{}})
	mux := http.NewServeMux()
	mux.Handle(path, handler)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	res, body := postJSON(t, srv.URL+recordconnect.RecordServiceGetProcedure, `{"index":"books","id":"missing"}`)
	require.Equal(t, http.StatusOK, res.StatusCode, string(body))
	assert.JSONEq(t, `{}`, string(body))
}

func TestCheckAuth(t *testing.T) {
	const (
		full      = "full-token"
		ro        = "ro-token"
		readProc  = "/ujds.index.v1.IndexService/Get"
		writeProc = "/ujds.index.v1.IndexService/Push"
	)

	tests := []struct {
		name      string
		token     string
		tokenRO   string
		presented string
		procedure string
		wantCode  connect.Code
		wantErr   bool
	}{
		{
			name:      "auth disabled allows anything",
			token:     "",
			tokenRO:   "",
			presented: "",
			procedure: writeProc,
			wantErr:   false,
		},
		{
			name:      "full token on read method allowed",
			token:     full,
			tokenRO:   ro,
			presented: full,
			procedure: readProc,
			wantErr:   false,
		},
		{
			name:      "full token on write method allowed",
			token:     full,
			tokenRO:   ro,
			presented: full,
			procedure: writeProc,
			wantErr:   false,
		},
		{
			name:      "ro token on read method allowed",
			token:     full,
			tokenRO:   ro,
			presented: ro,
			procedure: readProc,
			wantErr:   false,
		},
		{
			name:      "ro token on write method returns PermissionDenied",
			token:     full,
			tokenRO:   ro,
			presented: ro,
			procedure: writeProc,
			wantErr:   true,
			wantCode:  connect.CodePermissionDenied,
		},
		{
			name:      "unknown token returns Unauthenticated",
			token:     full,
			tokenRO:   ro,
			presented: "wrong",
			procedure: readProc,
			wantErr:   true,
			wantCode:  connect.CodeUnauthenticated,
		},
		{
			name:      "empty presented token returns Unauthenticated",
			token:     full,
			tokenRO:   ro,
			presented: "",
			procedure: readProc,
			wantErr:   true,
			wantCode:  connect.CodeUnauthenticated,
		},
		{
			name:      "ro token not configured falls through to Unauthenticated",
			token:     full,
			tokenRO:   "",
			presented: ro,
			procedure: readProc,
			wantErr:   true,
			wantCode:  connect.CodeUnauthenticated,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := checkAuth(tc.token, tc.tokenRO, tc.presented, tc.procedure)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				cerr, ok := err.(*connect.Error)
				if !ok {
					t.Fatalf("expected *connect.Error, got %T", err)
				}
				if cerr.Code() != tc.wantCode {
					t.Fatalf("expected code %v, got %v", tc.wantCode, cerr.Code())
				}
			} else if err != nil {
				t.Fatalf("expected nil error, got %v", err)
			}
		})
	}
}
