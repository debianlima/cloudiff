package identity

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRESTLookupMapsUsersAndGroups(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer service-token" {
			t.Errorf("authorization = %q", got)
		}
		switch r.URL.Path {
		case "/api/v3/core/users/":
			if got := r.URL.Query().Get("search"); got != "ana" {
				t.Errorf("search = %q", got)
			}
			if got := r.URL.Query().Get("is_active"); got != "true" {
				t.Errorf("is_active = %q", got)
			}
			_, _ = w.Write([]byte(`{"pagination":{"count":2},"results":[
				{"pk":"u2","username":"ana","name":"Ana Souza","email":"ana@example.test","is_active":true,
				 "groups":[{"pk":"g1","name":"devs"},{"pk":"g2","name":"ops"}]},
				{"pk":"u1","username":"anabel","name":"","email":"","is_active":true,
				 "groups":[]}
			]}`))
		case "/api/v3/core/groups/":
			if r.URL.Query().Get("search") == "ana" {
				_, _ = w.Write([]byte(`{"results":[{"pk":"g9","name":"ana-team"}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"results":[{"pk":"g1","name":"devs"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	rest := NewREST(RESTConfig{BaseURL: server.URL, Token: "service-token"})
	result, err := rest.Lookup(context.Background(), "ana", "all")
	if err != nil {
		t.Fatal(err)
	}
	if !result.OK || result.Query != "ana" || result.Type != "all" {
		t.Fatalf("result = %+v", result)
	}
	if result.SecretsExposed == nil || *result.SecretsExposed {
		t.Fatal("secrets_exposed must be false")
	}
	if len(result.Items) != 3 {
		t.Fatalf("items = %+v; want 2 users + 1 group", result.Items)
	}
	// Users are sorted by username, then groups by name.
	if result.Items[0].Username != "ana" || result.Items[1].Username != "anabel" {
		t.Fatalf("user order = %v, %v", result.Items[0].Username, result.Items[1].Username)
	}
	ana := result.Items[0]
	if ana.FullName != "Ana Souza" || ana.Mail != "ana@example.test" || ana.Email != "ana@example.test" {
		t.Fatalf("user fields = %+v", ana)
	}
	if strings.Join(ana.Groups, ",") != "devs,ops" {
		t.Fatalf("groups = %v", ana.Groups)
	}
	if result.Items[2].Type != "group" || result.Items[2].Principal != "ana-team" {
		t.Fatalf("group item = %+v", result.Items[2])
	}
	if result.Items[2].Groups == nil {
		t.Fatal("group groups must be an empty array, never null")
	}
}

func TestRESTLookupResolvesUUIDGroupsWhenGroupsObjIsAbsent(t *testing.T) {
	calls := map[string]int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls[r.URL.Path]++
		switch r.URL.Path {
		case "/api/v3/core/users/":
			_, _ = w.Write([]byte(`{"results":[{"pk":"u1","username":"ana","name":"Ana","email":"a@b",
				"groups":["11111111-1111-1111-1111-111111111111"]}]}`))
		case "/api/v3/core/groups/":
			if r.URL.Query().Get("search") != "" {
				_, _ = w.Write([]byte(`{"results":[]}`))
				return
			}
			_, _ = w.Write([]byte(`{"results":[{"pk":"11111111-1111-1111-1111-111111111111","name":"devs"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	rest := NewREST(RESTConfig{BaseURL: server.URL, Token: "t"})
	result, err := rest.Lookup(context.Background(), "ana", "user")
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Items) != 1 || strings.Join(result.Items[0].Groups, ",") != "devs" {
		t.Fatalf("items = %+v", result.Items)
	}
}

func TestRESTLookupShortQueryReturnsEmptyWithoutCallingAuthentik(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected call to %s", r.URL.Path)
	}))
	defer server.Close()
	rest := NewREST(RESTConfig{BaseURL: server.URL, Token: "t"})
	result, err := rest.Lookup(context.Background(), "a", "user")
	if err != nil {
		t.Fatal(err)
	}
	if !result.OK || len(result.Items) != 0 || result.Items == nil {
		t.Fatalf("result = %+v", result)
	}
}

func TestRESTLookupFailsClosedWithoutConfiguration(t *testing.T) {
	rest := NewREST(RESTConfig{})
	result, err := rest.Lookup(context.Background(), "ana", "all")
	if err == nil {
		t.Fatal("expected an error")
	}
	if result.OK || result.Error != "authentik_lookup_failed" || result.ErrorType != "not_configured" {
		t.Fatalf("result = %+v", result)
	}
}

func TestRESTLookupMapsUpstreamFailures(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"detail":"forbidden"}`))
	}))
	defer server.Close()
	rest := NewREST(RESTConfig{BaseURL: server.URL, Token: "t"})
	result, err := rest.Lookup(context.Background(), "ana", "user")
	if err == nil {
		t.Fatal("expected an error")
	}
	if result.OK || result.Error != "authentik_lookup_failed" || result.ErrorType != "http_403" {
		t.Fatalf("result = %+v", result)
	}
}

func TestRESTLookupRejectsInvalidPayload(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`not json`))
	}))
	defer server.Close()
	rest := NewREST(RESTConfig{BaseURL: server.URL, Token: "t"})
	result, err := rest.Lookup(context.Background(), "ana", "user")
	if err == nil || result.ErrorType != "invalid_response" {
		t.Fatalf("result = %+v err=%v", result, err)
	}
}
