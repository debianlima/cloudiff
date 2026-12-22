package executor

import (
	"encoding/json"
	"testing"
)

func TestDeployResponseJSONContract(t *testing.T) {
	id := int64(1)
	resp := DeployResponse{
		DeployCore: DeployCore{
			OK:              true,
			Status:          "active",
			ProjectSlug:     "atalhos-cloudif-iff1860746",
			ArtifactImageID: "sha256:img",
			ContainerName:   "cloudif-prod-public-x",
			InternalHealth:  &HealthSample{Status: 200, SHA256: "abc", Size: 3},
			ExternalHealth:  &HealthSample{Status: 200, SHA256: "abc", Size: 3},
			BodySHA256:      "abc",
			AtomicSwitch:    true,
			PublicTraffic:   true,
			SecretsExposed:  false,
		},
		ReleaseID:  &id,
		Idempotent: false,
	}
	b, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"ok":true,"status":"active","project_slug":"atalhos-cloudif-iff1860746","artifact_image_id":"sha256:img","container_name":"cloudif-prod-public-x","previous_release_id":null,"internal_health":{"status":200,"sha256":"abc","size":3},"external_health":{"status":200,"sha256":"abc","size":3},"body_sha256":"abc","atomic_switch":true,"public_traffic":true,"rollback_ready":false,"secrets_exposed":false,"release_id":1,"idempotent":false}`
	if string(b) != want {
		t.Fatalf("deploy JSON mismatch\n got: %s\nwant: %s", b, want)
	}

	// Python replay omits release_id and sets idempotent.
	resp.Idempotent = true
	resp.ReleaseID = nil
	b, err = json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	want = `{"ok":true,"status":"active","project_slug":"atalhos-cloudif-iff1860746","artifact_image_id":"sha256:img","container_name":"cloudif-prod-public-x","previous_release_id":null,"internal_health":{"status":200,"sha256":"abc","size":3},"external_health":{"status":200,"sha256":"abc","size":3},"body_sha256":"abc","atomic_switch":true,"public_traffic":true,"rollback_ready":false,"secrets_exposed":false,"idempotent":true}`
	if string(b) != want {
		t.Fatalf("replay JSON mismatch\n got: %s\nwant: %s", b, want)
	}
}

func TestStatusResponseJSONContract(t *testing.T) {
	resp := StatusResponse{
		OK:             true,
		ProjectSlug:    "p",
		History:        []HistoryView{},
		PublicURL:      "https://example.test/p/",
		PublicTraffic:  false,
		SecretsExposed: false,
	}
	b, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"ok":true,"project_slug":"p","current":null,"history":[],"public_url":"https://example.test/p/","public_traffic":false,"secrets_exposed":false}`
	if string(b) != want {
		t.Fatalf("status JSON mismatch\n got: %s\nwant: %s", b, want)
	}

	prev := int64(0)
	resp.Current = &ReleaseView{ID: 1, ExecutionID: "prd_x", ImageID: "sha256:i", ContainerName: "c", Status: "active", CreatedAt: 1, PreviousReleaseID: &prev, BodySHA256: "h", ResultJSON: `{"ok":true}`}
	resp.History = []HistoryView{{ID: 1, ExecutionID: "prd_x", ImageID: "sha256:i", ContainerName: "c", Status: "active", CreatedAt: 1, PreviousReleaseID: &prev, BodySHA256: "h"}}
	resp.PublicTraffic = true
	b, err = json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	want = `{"ok":true,"project_slug":"p","current":{"id":1,"execution_id":"prd_x","image_id":"sha256:i","container_name":"c","status":"active","created_at":1,"previous_release_id":0,"body_sha256":"h","result_json":"{\"ok\":true}"},"history":[{"id":1,"execution_id":"prd_x","image_id":"sha256:i","container_name":"c","status":"active","created_at":1,"previous_release_id":0,"body_sha256":"h"}],"public_url":"https://example.test/p/","public_traffic":true,"secrets_exposed":false}`
	if string(b) != want {
		t.Fatalf("status current JSON mismatch\n got: %s\nwant: %s", b, want)
	}
}

func TestRollbackResponseJSONContract(t *testing.T) {
	resp := RollbackResponse{
		OK:              true,
		Status:          "rolled_back",
		FromReleaseID:   2,
		ToReleaseID:     1,
		ArtifactImageID: "sha256:i",
		ExternalHealth:  HealthSample{Status: 200, SHA256: "abc", Size: 3},
		AtomicSwitch:    true,
		PublicTraffic:   true,
		SecretsExposed:  false,
	}
	b, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"ok":true,"status":"rolled_back","from_release_id":2,"to_release_id":1,"artifact_image_id":"sha256:i","external_health":{"status":200,"sha256":"abc","size":3},"atomic_switch":true,"public_traffic":true,"secrets_exposed":false}`
	if string(b) != want {
		t.Fatalf("rollback JSON mismatch\n got: %s\nwant: %s", b, want)
	}
}
