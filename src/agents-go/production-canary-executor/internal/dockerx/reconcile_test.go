package dockerx

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"testing"
	"time"
)

func TestContainerInspectParsesAliasesLabelsAndCreated(t *testing.T) {
	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/containers/cloudif-prod-canary-abc/json" {
			t.Errorf("path = %q", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{
			"Id":"cid","Name":"/cloudif-prod-canary-abc","Created":"2026-12-14T10:00:00.123456789Z",
			"State":{"Running":true},
			"Config":{"Labels":{"org.cloudiff.kind":"production-canary"}},
			"NetworkSettings":{"Networks":{"cloudif-production-canary":{
				"IPAddress":"172.19.0.2","Aliases":["cloudif-prod-canary","cloudif-prod-canary-abc"]}}}
		}`))
	})
	info, err := client.ContainerInspect(context.Background(), "cloudif-prod-canary-abc")
	if err != nil {
		t.Fatalf("ContainerInspect: %v", err)
	}
	ep := info.Networks["cloudif-production-canary"]
	if ep.IPAddress != "172.19.0.2" {
		t.Fatalf("ip = %q", ep.IPAddress)
	}
	if len(ep.Aliases) != 2 || ep.Aliases[0] != "cloudif-prod-canary" {
		t.Fatalf("aliases = %+v", ep.Aliases)
	}
	if info.Labels["org.cloudiff.kind"] != "production-canary" {
		t.Fatalf("labels = %+v", info.Labels)
	}
	if info.CreatedAt.IsZero() || info.CreatedAt.UTC().Format(time.RFC3339) != "2026-12-14T10:00:00Z" {
		t.Fatalf("created = %v", info.CreatedAt)
	}
}

func TestListContainersSendsLabelFilterAndParses(t *testing.T) {
	var gotFilters map[string][]string
	client, calls := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/containers/json" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if r.URL.Query().Get("all") != "1" {
			t.Errorf("all = %q", r.URL.Query().Get("all"))
		}
		raw, err := url.QueryUnescape(r.URL.Query().Get("filters"))
		if err != nil {
			t.Errorf("filters unescape: %v", err)
		}
		if err := json.Unmarshal([]byte(raw), &gotFilters); err != nil {
			t.Errorf("filters json: %v (%s)", err, raw)
		}
		_, _ = w.Write([]byte(`[
			{"Id":"cid1","Names":["/cloudif-prod-canary-aaaaaaaaaa"],"Created":1700000000,
			 "Labels":{"org.cloudiff.kind":"production-canary"}},
			{"Id":"cid2","Names":["/cloudif-prod-canary-bbbbbbbbbb"],"Created":1700000100,
			 "Labels":{"org.cloudiff.kind":"production-canary"}}
		]`))
	})
	items, err := client.ListContainers(context.Background(), map[string]string{
		"org.cloudiff.kind":       "production-canary",
		"org.cloudiff.managed-by": "cloudiff-production-canary-executor",
	})
	if err != nil {
		t.Fatalf("ListContainers: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("items = %+v", items)
	}
	if items[0].Name != "cloudif-prod-canary-aaaaaaaaaa" || items[0].ID != "cid1" {
		t.Fatalf("item0 = %+v", items[0])
	}
	if items[0].CreatedAt.Unix() != 1700000000 {
		t.Fatalf("created = %v", items[0].CreatedAt)
	}
	labels := gotFilters["label"]
	if len(labels) != 2 {
		t.Fatalf("filters = %+v", gotFilters)
	}
	set := map[string]bool{labels[0]: true, labels[1]: true}
	for _, want := range []string{
		"org.cloudiff.kind=production-canary",
		"org.cloudiff.managed-by=cloudiff-production-canary-executor",
	} {
		if !set[want] {
			t.Fatalf("filter %q missing from %+v", want, labels)
		}
	}
	if len(*calls) != 1 || (*calls)[0].Method != http.MethodGet {
		t.Fatalf("calls = %+v", *calls)
	}
}
