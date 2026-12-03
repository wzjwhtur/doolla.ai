package cli

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	doolla "doolla.ai/sdk"
	"doolla.ai/sdk/access"
	"doolla.ai/sdk/accessadmin"
	"doolla.ai/sdk/integrations/database"
)

type accessOptions struct{ dir, route, routesFile, identities string }

func (o *accessOptions) register(f *flag.FlagSet) {
	f.StringVar(&o.dir, "access-store", os.Getenv("DOOLLA_ACCESS_STORE"), "Versioned data access policy directory")
	f.StringVar(&o.route, "access-route", os.Getenv("DOOLLA_ACCESS_ROUTE"), "Default access route ID")
	f.StringVar(&o.routesFile, "access-routes", os.Getenv("DOOLLA_ACCESS_ROUTES"), "Named database routes JSON file")
	f.StringVar(&o.identities, "access-identities", os.Getenv("DOOLLA_ACCESS_IDENTITIES"), "Trusted principal and bearer digest JSON file")
}

type routeConfig struct {
	ID       string `json:"id"`
	Database string `json:"database"`
	DSNEnv   string `json:"dsn_env"`
}

func readAccessConfig(path string, dst any) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() || st.Size() > 1<<20 {
		return errors.New("invalid access configuration size or type")
	}
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&json.RawMessage{}); err != io.EOF {
		return errors.New("expected a single JSON document")
	}
	return nil
}

// All connections belong to the operator. A query may choose a registered
// route ID but can never supply a connection string or create a driver.
func (o accessOptions) open(ctx context.Context, primaryDB *sql.DB, driver string, files doolla.ResultFiles, limits doolla.SQLResultLimits, options *doolla.ServerOptions) (*doolla.DataAccess, func(), error) {
	closeDBs := []*sql.DB{}
	closeAll := func() {
		for _, db := range closeDBs {
			_ = db.Close()
		}
	}
	fail := func(err error) (*doolla.DataAccess, func(), error) { closeAll(); return nil, nil, err }
	if o.dir == "" {
		if o.routesFile != "" || o.route != "" || o.identities != "" {
			return fail(errors.New("access settings require access-store"))
		}
		return nil, closeAll, nil
	}
	store, err := access.OpenStore(o.dir)
	if err != nil {
		return fail(err)
	}
	defaultRoute := o.route
	routes := []doolla.DataRoute{}
	if primaryDB != nil {
		if defaultRoute == "" {
			defaultRoute = driver
		}
		routes = append(routes, doolla.DataRoute{ID: defaultRoute, Dialect: driver, DB: primaryDB})
	}
	if o.routesFile != "" {
		var config []routeConfig
		if err := readAccessConfig(o.routesFile, &config); err != nil {
			return fail(err)
		}
		for _, r := range config {
			if r.ID == "" || r.DSNEnv == "" || os.Getenv(r.DSNEnv) == "" {
				return fail(fmt.Errorf("missing ID or configured DSN for route %q", r.ID))
			}
			var db *sql.DB
			if r.Database == "sqlite" {
				db, err = doolla.OpenSQLite(os.Getenv(r.DSNEnv))
			} else {
				db, err = database.Open(r.Database, os.Getenv(r.DSNEnv))
			}
			if err != nil {
				return fail(fmt.Errorf("cannot open data route %q", r.ID))
			}
			closeDBs = append(closeDBs, db)
			probe, cancel := context.WithTimeout(ctx, 15*time.Second)
			err = db.PingContext(probe)
			cancel()
			if err != nil {
				return fail(fmt.Errorf("cannot connect to data route %q", r.ID))
			}
			routes = append(routes, doolla.DataRoute{ID: r.ID, Dialect: r.Database, DB: db})
		}
	}
	a, err := doolla.NewDataAccess(store, routes, defaultRoute)
	if err != nil {
		return fail(err)
	}
	options.DataAccess = a
	options.Admin = accessadmin.New(store)
	options.ResultFiles = files
	options.QueryLimits = limits
	return a, closeAll, nil
}

type identityEntry struct {
	TokenSHA256 string `json:"token_sha256"`
	access.Principal
}

func loadIdentities(path string) (map[[32]byte]access.Principal, error) {
	var records []identityEntry
	if err := readAccessConfig(path, &records); err != nil {
		return nil, err
	}
	out := map[[32]byte]access.Principal{}
	for _, e := range records {
		digest, err := hex.DecodeString(e.TokenSHA256)
		if err != nil || len(digest) != 32 {
			return nil, errors.New("invalid bearer credential digest")
		}
		key := [32]byte(digest)
		if _, ok := out[key]; ok || e.ID == "" || e.Tenant == "" {
			return nil, errors.New("invalid or duplicate access identity")
		}
		out[key] = e.Principal
	}
	return out, nil
}

func (o accessOptions) userResolver(base doolla.UserResolver, listen string, output io.Writer, options *doolla.ServerOptions) (doolla.UserResolver, func(), error) {
	if o.dir == "" {
		return base, func() {}, nil
	}
	if base == nil {
		base = doolla.BrowserUsers()
	}
	if o.identities != "" {
		if _, err := loadIdentities(o.identities); err != nil {
			return nil, nil, err
		}
	}
	var login *localAdmin
	host, _, _ := net.SplitHostPort(listen)
	if host == "localhost" || net.ParseIP(host).IsLoopback() {
		var err error
		login, err = newLocalAdmin(o.dir)
		if err != nil {
			return nil, nil, err
		}
		options.AdminLogin = login
		fmt.Fprintln(output, "Local policy administration: /admin/login (one-time code file:", login.file+")")
	}
	resolve := func(w http.ResponseWriter, r *http.Request) (doolla.User, error) {
		if header := r.Header.Get("Authorization"); header != "" {
			bearer, ok := strings.CutPrefix(header, "Bearer ")
			if !ok || bearer == "" {
				return doolla.User{}, errors.New("invalid identity")
			}
			if o.identities != "" {
				// Synchronous reload means a revoked credential or group never
				// depends on a process restart, including WebSocket frames.
				ids, err := loadIdentities(o.identities)
				if err != nil {
					return doolla.User{}, err
				}
				if pr, ok := ids[sha256.Sum256([]byte(bearer))]; ok {
					return doolla.AccessUser(pr)
				}
			}
			// The existing administrative bearer may manage policy. An anonymous
			// browser cookie must never turn an unknown bearer into a login.
			user, err := base(w, r)
			if err != nil || !slices.Contains(user.Groups, "admin") {
				return doolla.User{}, errors.New("invalid bearer token")
			}
			return user, nil
		}
		if login != nil && login.authenticated(r) {
			return doolla.User{ID: "local-policy-admin", Groups: []string{"policy-admin"}}, nil
		}
		return base(w, r)
	}
	return resolve, func() {
		if login != nil {
			login.close()
		}
	}, nil
}
