package auth

import (
	"context"
	"net/http"

	logctx "github.com/alcounit/browser-controller/pkg/log"
)

const (
	OwnerHeader = "X-Selenosis-Owner"
	OwnerEnv    = "SELENOSIS_OWNER"
)

type Owner struct {
	Name string
}

type ownerKeyType struct{}

var ownerKey = ownerKeyType{}

func WithOwner(ctx context.Context, o Owner) context.Context {
	return context.WithValue(ctx, ownerKey, o)
}

func OwnerFrom(ctx context.Context) (Owner, bool) {
	o, ok := ctx.Value(ownerKey).(Owner)
	return o, ok
}

func OwnerMiddleware(owner string, reject http.HandlerFunc) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
			if owner != "" && req.Header.Get(OwnerHeader) != owner {
				log := logctx.FromContext(req.Context())
				log.Warn().Msg("request rejected: caller is not the session owner")
				reject(rw, req)
				return
			}

			req.Header.Del(OwnerHeader)
			next.ServeHTTP(rw, req)
		})
	}
}
