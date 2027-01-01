package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/ashep/go-app/dbmigrator"
	"github.com/ashep/go-app/health"
	"github.com/ashep/go-app/httpserver"
	"github.com/ashep/go-app/prommetrics"
	"github.com/ashep/go-app/runner"
	"github.com/ashep/ujds/internal/indexrepo"
	"github.com/ashep/ujds/internal/recordrepo"
	"github.com/ashep/ujds/internal/rpc/indexhandler"
	"github.com/ashep/ujds/internal/rpc/recordhandler"
	"github.com/ashep/ujds/internal/validation"
	indexconnect "github.com/ashep/ujds/sdk/proto/ujds/index/v1/v1connect"
	recordconnect "github.com/ashep/ujds/sdk/proto/ujds/record/v1/v1connect"
	"github.com/ashep/ujds/sql"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

type protoJSONCodec struct{}

func (protoJSONCodec) Name() string { return "json" }

func (protoJSONCodec) Marshal(message any) ([]byte, error) {
	msg, ok := message.(proto.Message)
	if !ok {
		return nil, fmt.Errorf("message %T does not implement proto.Message", message)
	}
	return protojson.MarshalOptions{EmitDefaultValues: true}.Marshal(msg)
}

func (protoJSONCodec) Unmarshal(data []byte, message any) error {
	msg, ok := message.(proto.Message)
	if !ok {
		return fmt.Errorf("message %T does not implement proto.Message", message)
	}
	if len(data) == 0 {
		return errors.New("zero-length payload is not a valid JSON object")
	}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(data, msg); err != nil {
		return fmt.Errorf("unmarshal into %T: %w", message, err)
	}
	return nil
}

func newRecordServiceHandler(
	handler recordconnect.RecordServiceHandler,
	opts ...connect.HandlerOption,
) (string, http.Handler) {
	allOpts := append([]connect.HandlerOption{connect.WithCodec(protoJSONCodec{})}, opts...)
	return recordconnect.NewRecordServiceHandler(handler, allOpts...)
}

var readOnlyProcedures = map[string]bool{
	indexconnect.IndexServiceGetProcedure:       true,
	indexconnect.IndexServiceListProcedure:      true,
	recordconnect.RecordServiceGetProcedure:     true,
	recordconnect.RecordServiceFindProcedure:    true,
	recordconnect.RecordServiceHistoryProcedure: true,
}

func checkAuth(token, tokenRO, presented, procedure string) error {
	if token == "" {
		return nil
	}
	if presented == token {
		return nil
	}
	if tokenRO != "" && presented == tokenRO {
		if readOnlyProcedures[procedure] {
			return nil
		}
		return connect.NewError(connect.CodePermissionDenied, errors.New("permission denied"))
	}
	return connect.NewError(connect.CodeUnauthenticated, errors.New("not authorized"))
}

func Run(rt *runner.Runtime[Config]) error { //nolint:cyclop // to do
	l := rt.Log
	cfg := rt.Cfg

	if cfg.Server.Addr == "" {
		cfg.Server.Addr = ":9000"
	}

	migRes, err := dbmigrator.RunPostgres(cfg.DB.DSN, l, dbmigrator.Source{FS: sql.FS, Path: "migrations"})
	if err != nil {
		return fmt.Errorf("migrate db: %w", err)
	}
	if migRes.PrevVersion != migRes.NewVersion {
		l.Info().
			Uint("from", migRes.PrevVersion).
			Uint("to", migRes.NewVersion).
			Msg("database migrated")
	}

	pgx, err := pgxpool.New(rt.Ctx, cfg.DB.DSN)
	if err != nil {
		return fmt.Errorf("connect to db: %w", err)
	}
	defer pgx.Close()

	db := stdlib.OpenDBFromPool(pgx)

	srv := httpserver.New(httpserver.WithAddr(rt.Cfg.Server.Addr))
	health.RegisterServer(srv)
	prommetrics.RegisterServer(rt.AppName, rt.AppVersion, srv)

	idxNameValidator := validation.NewIndexNameValidator()
	recIDValidator := validation.NewRecordIDValidator()
	recDataValidator := validation.NewJSONValidator(cfg.Validation.IndexStruct)

	ir := indexrepo.New(db, idxNameValidator, rt.Log)
	rr := recordrepo.New(db, idxNameValidator, recIDValidator, rt.Log)

	icps := connect.WithInterceptors(auth(rt.Cfg.Server.AuthToken, rt.Cfg.Server.AuthTokenRO))

	indexPath, indexHandler := indexconnect.NewIndexServiceHandler(
		indexhandler.New(ir, recDataValidator, idxNameValidator, time.Now, rt.Log),
		icps,
	)
	srv.Handle(indexPath, cors(indexHandler))

	recordPath, recordHandler := newRecordServiceHandler(
		recordhandler.New(ir, rr, idxNameValidator, recIDValidator, recDataValidator, time.Now, rt.Log),
		icps,
	)
	srv.Handle(recordPath, cors(recordHandler))

	var resErr error
	rt.Log.Info().Str("addr", srv.Listener().Addr().String()).Msg("starting")
	if srvErr := srv.Run(rt.Ctx); srvErr != nil {
		if !errors.Is(srvErr, http.ErrServerClosed) {
			resErr = errors.Join(resErr, fmt.Errorf("server: %w", srvErr))
		}
	}

	return resErr
}

func auth(token, tokenRO string) connect.UnaryInterceptorFunc {
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			presented := strings.ReplaceAll(req.Header().Get("Authorization"), "Bearer ", "")
			if err := checkAuth(token, tokenRO, presented, req.Spec().Procedure); err != nil {
				return nil, err
			}
			return next(ctx, req)
		}
	}
}

func cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Access-Control-Allow-Headers", "*")
		w.Header().Add("Access-Control-Allow-Methods", "*")
		w.Header().Add("Access-Control-Allow-Origin", "*")
		w.Header().Add("Access-Control-Expose-Headers", "*")

		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		next.ServeHTTP(w, r)
	})
}
