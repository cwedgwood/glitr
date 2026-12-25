package appliance

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/cwedgwood/glitr/applog"
	"github.com/cwedgwood/glitr/lio"
)

// Handler returns the REST API, served under [APIPrefix].
func Handler(c *Coordinator) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		// Everything that stands is served whatever the verdict: a failed
		// reconcile says nothing new about fencing, so the warnings from before
		// it matter then most of all.
		h := c.HealthSnapshot()
		status := h.Status()
		body := map[string]any{"status": status}
		for _, d := range h.conditions() {
			if d.present() {
				body[d.key] = d.value()
			}
		}
		if !h.CheckedAt.IsZero() {
			// To the nanosecond, or two checks in one second can't be told apart.
			body["pr_checked_at"] = h.CheckedAt.UTC().Format(time.RFC3339Nano)
		}
		// A warning is still 200: the appliance is up, and a probe that
		// restarted it would mend nothing and disturb the volumes that are fine.
		code := http.StatusOK
		if h.Degraded {
			body["error"] = h.Detail
			code = http.StatusServiceUnavailable
		}
		raw, _ := json.Marshal(body) // strings and lists of them cannot fail
		raw = append(raw, '\n')
		// Sent in full before this returns, because the access log is written
		// next and can block. The connection is held up with it, so it is not
		// offered for the next probe.
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
		w.Header().Set("Connection", "close")
		w.WriteHeader(code)
		_, _ = w.Write(raw)
		_ = http.NewResponseController(w).Flush()
	})

	mux.HandleFunc("GET /target", func(w http.ResponseWriter, r *http.Request) {
		iqn, portals := c.Target()
		writeJSON(w, http.StatusOK, map[string]any{"target_iqn": iqn, "portals": portals})
	})

	// PUT: the body is the complete list. Portals can't be added one at a time,
	// because a wildcard can't bind while another address holds its port.
	mux.HandleFunc("PUT /target/portals", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			// Each is "ip" or "ip:port", as for the -portals flag.
			Portals []string `json:"portals"`
			// Port is for entries without one.
			Port uint16 `json:"port"`
		}
		if !readJSON(w, r, &req) {
			return
		}
		if req.Port == 0 {
			req.Port = lio.DefaultPortalPort
		}
		// SetPortals says why an empty list is refused. ParsePortals would call
		// it a malformed address.
		if len(req.Portals) == 0 {
			_, err := c.SetPortals(opCtx(r), nil)
			respond(w, nil, http.StatusOK, err)
			return
		}
		parsed, perr := ParsePortals(strings.Join(req.Portals, ","), req.Port)
		if perr != nil {
			errResp(w, http.StatusBadRequest, perr.Error())
			return
		}
		out, err := c.SetPortals(opCtx(r), parsed)
		respond(w, map[string]any{"portals": out}, http.StatusOK, err)
	})

	// Volumes and snapshots, in two collections. The kind comes from the route,
	// so one of each may have the same name.
	for _, k := range []Kind{KindVolume, KindSnapshot} {
		kind, coll := k, collectionOf(k)

		mux.HandleFunc("POST /"+coll, func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Name       string `json:"name"`
				Size       int64  `json:"size"`
				BlockSize  int    `json:"block_size"`
				Source     string `json:"source"`
				SourceKind string `json:"source_kind"`
			}
			if !readJSON(w, r, &req) {
				return
			}
			srcKind, err := sourceKind(kind, req.SourceKind)
			if err != nil {
				errRespFor(w, err)
				return
			}
			cr := CreateRequest{Name: req.Name, Size: req.Size, BlockSize: req.BlockSize,
				Source: req.Source, SourceKind: srcKind}
			o, created, err := c.Create(opCtx(r), kind, cr)
			respond(w, o, createdCode(created), err)
		})

		mux.HandleFunc("GET /"+coll, func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, c.List(kind))
		})

		mux.HandleFunc("GET /"+coll+"/{name}", func(w http.ResponseWriter, r *http.Request) {
			o, err := c.Get(kind, r.PathValue("name"))
			respond(w, o, http.StatusOK, err)
		})

		mux.HandleFunc("PATCH /"+coll+"/{name}", func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Name string `json:"name"`
			}
			if !readJSON(w, r, &req) {
				return
			}
			o, err := c.Rename(opCtx(r), kind, r.PathValue("name"), req.Name)
			respond(w, o, http.StatusOK, err)
		})

		mux.HandleFunc("DELETE /"+coll+"/{name}", func(w http.ResponseWriter, r *http.Request) {
			err := c.Delete(opCtx(r), kind, r.PathValue("name"))
			respond(w, map[string]string{"deleted": r.PathValue("name")}, http.StatusOK, err)
		})

		mux.HandleFunc("POST /"+coll+"/{name}/resize", func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Size int64 `json:"size"`
			}
			if !readJSON(w, r, &req) {
				return
			}
			rescan, err := c.Resize(opCtx(r), kind, r.PathValue("name"), req.Size)
			respond(w, map[string]bool{"rescan_required": rescan}, http.StatusOK, err)
		})

		// A POST, because it is an action: every initiator loses the device
		// briefly, each time. confirm has to be the object's name. That catches
		// an empty body, a fixed one and a name copied from the wrong row; it
		// does not authorize anyone.
		mux.HandleFunc("POST /"+coll+"/{name}/clear-reservation", func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Confirm string `json:"confirm"`
			}
			if !readJSON(w, r, &req) {
				return
			}
			out, err := c.ClearReservation(opCtx(r), kind, r.PathValue("name"), req.Confirm)
			respondCleared(w, out, err)
		})

		mux.HandleFunc("POST /"+coll+"/{name}/connections", func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Host string `json:"host"`
				LUN  *int   `json:"lun"`
			}
			if !readJSON(w, r, &req) {
				return
			}
			lun, given := 0, req.LUN != nil
			if given {
				lun = *req.LUN
			}
			info, created, err := c.Connect(opCtx(r), kind, r.PathValue("name"), req.Host, lun, given)
			respond(w, info, createdCode(created), err)
		})

		mux.HandleFunc("DELETE /"+coll+"/{name}/connections/{host}", func(w http.ResponseWriter, r *http.Request) {
			warning, err := c.Disconnect(opCtx(r), kind, r.PathValue("name"), r.PathValue("host"))
			respondWithWarning(w, map[string]any{"disconnected": r.PathValue("name")}, warning, err)
		})

		mux.HandleFunc("GET /"+coll+"/{name}/connections", func(w http.ResponseWriter, r *http.Request) {
			v, err := c.ListConnections(r.PathValue("name"), kind, "")
			respond(w, v, http.StatusOK, err)
		})
	}

	// object_kind is needed when a volume and a snapshot share the name in
	// object.
	mux.HandleFunc("GET /connections", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		v, err := c.ListConnections(q.Get("object"), Kind(q.Get("object_kind")), q.Get("host"))
		respond(w, v, http.StatusOK, err)
	})

	mux.HandleFunc("POST /hosts", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Name string   `json:"name"`
			IQNs []string `json:"iqns"`
		}
		if !readJSON(w, r, &req) {
			return
		}
		h, created, err := c.CreateHost(opCtx(r), req.Name, req.IQNs)
		respond(w, h, createdCode(created), err)
	})

	mux.HandleFunc("GET /hosts", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, c.ListHosts())
	})

	mux.HandleFunc("GET /hosts/{name}", func(w http.ResponseWriter, r *http.Request) {
		h, err := c.GetHost(r.PathValue("name"))
		respond(w, h, http.StatusOK, err)
	})

	mux.HandleFunc("PATCH /hosts/{name}", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Name string `json:"name"`
		}
		if !readJSON(w, r, &req) {
			return
		}
		h, err := c.RenameHost(opCtx(r), r.PathValue("name"), req.Name)
		respond(w, h, http.StatusOK, err)
	})

	// PUT replaces the bindings; PATCH adds and removes. A caller that had to
	// restate them all could drop one by accident, and with it a reservation.
	mux.HandleFunc("PUT /hosts/{name}/iqns", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			IQNs []string `json:"iqns"`
		}
		if !readJSON(w, r, &req) {
			return
		}
		// A misspelled key must not read as "drop every binding", which
		// releases the reservations those initiators hold.
		if req.IQNs == nil {
			errResp(w, http.StatusBadRequest,
				`"iqns" is required; send "iqns":[] to remove every binding`)
			return
		}
		h, warning, err := c.SetBindings(opCtx(r), r.PathValue("name"), req.IQNs, nil, nil)
		respondWithWarning(w, map[string]any{"host": h}, warning, err)
	})

	mux.HandleFunc("PATCH /hosts/{name}/iqns", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Add    []string `json:"add"`
			Remove []string `json:"remove"`
		}
		if !readJSON(w, r, &req) {
			return
		}
		h, warning, err := c.SetBindings(opCtx(r), r.PathValue("name"), nil, req.Add, req.Remove)
		respondWithWarning(w, map[string]any{"host": h}, warning, err)
	})

	mux.HandleFunc("DELETE /hosts/{name}", func(w http.ResponseWriter, r *http.Request) {
		respond(w, map[string]string{"deleted": r.PathValue("name")}, http.StatusOK,
			c.DeleteHost(opCtx(r), r.PathValue("name")))
	})

	mux.HandleFunc("GET /hosts/{name}/connections", func(w http.ResponseWriter, r *http.Request) {
		v, err := c.ListConnections("", "", r.PathValue("name"))
		respond(w, v, http.StatusOK, err)
	})

	// Unversioned paths are not served, but say where the API is.
	top := http.NewServeMux()
	// CaptureRoute goes inside StripPrefix, which clones the request: from
	// outside, the access log would see only the mount pattern.
	top.Handle(APIPrefix+"/", http.StripPrefix(APIPrefix, applog.CaptureRoute(jsonMuxErrors(mux))))
	top.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		errResp(w, http.StatusNotFound, "the API is served under "+APIPrefix+"/")
	})
	return top
}

// APIPrefix is where the REST API is mounted.
const APIPrefix = "/v1"

// jsonMuxErrors serves mux, turning its own plain-text 404 and 405 into this
// API's error body. A catch-all pattern can't: it would match every method, and
// turn each 405 into a 404.
func jsonMuxErrors(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h, pattern := mux.Handler(r); pattern == "" {
			own := muxAnswer{header: http.Header{}}
			h.ServeHTTP(&own, r)
			switch own.code {
			case http.StatusNotFound:
				errResp(w, own.code, "no such endpoint: "+r.URL.Path)
				return
			case http.StatusMethodNotAllowed:
				allow := own.header.Get("Allow")
				w.Header().Set("Allow", allow)
				errResp(w, own.code, r.Method+" is not supported here (use "+allow+")")
				return
			}
		}
		mux.ServeHTTP(w, r)
	})
}

// muxAnswer keeps the status and headers of a response and drops its body.
type muxAnswer struct {
	header http.Header
	code   int
}

func (a *muxAnswer) Header() http.Header         { return a.header }
func (a *muxAnswer) WriteHeader(code int)        { a.code = code }
func (a *muxAnswer) Write(b []byte) (int, error) { return len(b), nil }

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func errResp(w http.ResponseWriter, code int, msg string) {
	errRespFor(w, statusErr(code, "%s", msg))
}

// opCtx is the context an operation runs under: the request's values, without
// its cancellation. A write to configfs can't be interrupted, and a change must
// not stop halfway because the client went away.
func opCtx(r *http.Request) context.Context { return applog.Observability(r.Context()) }

// errBody is the reply to a call that failed. The code is what a client
// branches on.
func errBody(se *StatusError) map[string]any {
	return map[string]any{"error": se.Msg, "code": se.ErrorCode()}
}

func errRespFor(w http.ResponseWriter, err error) {
	se := asStatus(err)
	writeJSON(w, se.Code, errBody(se))
}

// createdCode is 201 when a call made something and 200 when it returned what
// was already there, so that a caller repeating a create knows which happened.
func createdCode(created bool) int {
	if created {
		return http.StatusCreated
	}
	return http.StatusOK
}

// respondWithWarning writes a result with its warning, on failure too: the
// reconcile can fail after the change is durable and the fence lost.
func respondWithWarning(w http.ResponseWriter, v map[string]any, warning string, err error) {
	code := http.StatusOK
	if err != nil {
		se := asStatus(err)
		code, v = se.Code, errBody(se)
	}
	if warning != "" {
		v["warning"] = warning
	}
	writeJSON(w, code, v)
}

// respondCleared writes the result of a clear, on failure too: it says what the
// reservation was, which can't be read any more.
func respondCleared(w http.ResponseWriter, out ClearedReservation, err error) {
	if err != nil {
		se := asStatus(err)
		writeJSON(w, se.Code, struct {
			Error string `json:"error"`
			Code  string `json:"code"`
			ClearedReservation
		}{se.Msg, se.ErrorCode(), out})
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// collectionOf is the URL collection a kind is served under.
func collectionOf(k Kind) string {
	if k == KindSnapshot {
		return "snapshots"
	}
	return "volumes"
}

// sourceKind says what kind a create's source is. By default a snapshot is
// taken of a volume, and a volume is made from a snapshot.
func sourceKind(target Kind, given string) (Kind, error) {
	switch Kind(given) {
	case KindVolume, KindSnapshot:
		return Kind(given), nil
	case "":
		if target == KindSnapshot {
			return KindVolume, nil
		}
		return KindSnapshot, nil
	}
	return "", statusErrCode(http.StatusBadRequest, CodeInvalidInput,
		"unknown source_kind %q (use %q or %q)", given, KindVolume, KindSnapshot)
}

// respond writes v with okCode, or the error with the status it carries.
func respond(w http.ResponseWriter, v any, okCode int, err error) {
	if err != nil {
		errRespFor(w, err)
		return
	}
	writeJSON(w, okCode, v)
}

// readJSON decodes the one JSON value in the request body, up to 1 MiB. On
// error it answers 400 and returns false.
func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(v); err != nil {
		errResp(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return false
	}
	// Decode stops after one value. Anything but the end of the body after it
	// means this is not the request the caller meant to send.
	if _, err := dec.Token(); err != io.EOF {
		errResp(w, http.StatusBadRequest, "invalid JSON body: data after the first value")
		return false
	}
	return true
}
