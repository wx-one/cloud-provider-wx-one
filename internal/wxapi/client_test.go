package wxapi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestLoginWaitsForAnother(t *testing.T) {
	defer func(d time.Duration) { loginWait = d }(loginWait)
	loginWait = time.Millisecond
	busy, asked := 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/challenge" {
			if asked++; asked <= busy {
				w.WriteHeader(http.StatusConflict)
				io.WriteString(w, `{"error":"Conflict"}`)
				return
			}
			io.WriteString(w, `{"salt":"s","challenge":"c","date":"d","rounds":3}`)
			return
		}
		w.Header().Set("Set-Cookie", "sid=a")
		io.WriteString(w, `{"ok":true}`)
	}))
	defer srv.Close()
	for _, tc := range []struct {
		busy, asked int
		ok          bool
	}{{0, 1, true}, {3, 4, true}, {99, loginTries, false}} {
		busy, asked = tc.busy, 0
		_, err := New(srv.URL, "u", "secret", "p").login(context.Background())
		if (err == nil) != tc.ok || asked != tc.asked {
			t.Errorf("busy %d: asked %d, %v", tc.busy, asked, err)
		}
	}
}

func TestLoginAgainAndPages(t *testing.T) {
	logins, valid := 0, ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/challenge":
			io.WriteString(w, `{"salt":"s","challenge":"c","date":"d","rounds":3}`)
		case "/login":
			if strings.Contains(string(body), "secret") {
				t.Error("the password was sent")
			}
			logins++
			valid = "sid=" + string(rune('a'+logins))
			w.Header().Set("Set-Cookie", valid+"; Path=/; HttpOnly")
			io.WriteString(w, `{"ok":true}`)
		case "/graphql":
			if r.Header.Get("Cookie") != valid {
				io.WriteString(w, `{"errors":[{"message":"Must be logged in!","extensions":{"code":"FORBIDDEN"}}]}`)
				return
			}
			var in struct {
				Query     string
				Variables struct{ Pagination struct{ Cursor string } }
			}
			json.Unmarshal(body, &in)
			switch {
			case strings.Contains(in.Query, "deleteLoadBalancer("):
				io.WriteString(w, `{"errors":[{"message":"Load balancer not found","extensions":{"code":"NOT_FOUND"}}],"data":{"deleteLoadBalancer":null}}`)
			case strings.Contains(in.Query, "getLoadBalancerList"):
				io.WriteString(w, `{"data":{"getLoadBalancerList":{"code":200,"err":null,"msg":[{"id":"l","name":"n","description":null,"frontendIPs":[{"id":"f","floatingIPId":"ip","ipVersion":"IPv4","ip":"203.0.113.1","status":null}],"backends":[{"id":"b","members":[{"vmId":"v"}],"healthCheck":null}],"rules":[{"id":"r","frontendIPId":"f","backend":"b","frontendPort":80}]}]}}}`)
			case in.Variables.Pagination.Cursor == "":
				io.WriteString(w, `{"data":{"getInstanceList":{"code":200,"msg":[{"id":"1"}],"pagination":{"nextCursor":"x","hasNext":true}}}}`)
			default:
				io.WriteString(w, `{"data":{"getInstanceList":{"code":200,"msg":[{"id":"2"}],"pagination":{"nextCursor":"y","hasNext":false}}}}`)
			}
		}
	}))
	defer srv.Close()
	c, ctx := New(srv.URL, "u", "secret", "p"), context.Background()
	if in, err := c.Instances(ctx); err != nil || len(in) != 2 {
		t.Fatal(in, err)
	}
	valid = "ended"
	l, err := c.LoadBalancers(ctx)
	if err != nil || logins != 2 {
		t.Fatal(err, logins)
	}
	if f := l[0].FrontendIPs[0]; f.FloatingIPID != "ip" || l[0].Rules[0].FrontendIPID != "f" || l[0].Backends[0].Members[0].VMID != "v" {
		t.Fatalf("%+v", l)
	}
	if err := c.DeleteLoadBalancer(ctx, "l"); !IsNotFound(err) {
		t.Fatal(err)
	}
}
