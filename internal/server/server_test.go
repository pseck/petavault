package server

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"petavault/internal/storage"
)

func TestServerDriveOpsAndShareFlow(t *testing.T) {
	eng, err := storage.InitPool(storage.InitOptions{
		RootDir:          t.TempDir(),
		TargetCapacityGB: 1_000_000,
		DataShards:       8,
		ParityShards:     2,
		VolumeCount:      10,
		Compression:      true,
		Encryption:       true,
		CreateDefaultBkt: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	srv := New(eng, ":9000")
	ts := httptest.NewServer(srv)
	defer ts.Close()
	c := ts.Client()

	// 1. Check UI index served
	resp, err := c.Get(ts.URL + "/")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / failed: err=%v status=%v", err, resp.StatusCode)
	}
	uiHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(uiHTML), "PetaVault") {
		t.Fatalf("expected PetaVault UI HTML")
	}

	// 2. Upload via multipart endpoint
	var mp bytes.Buffer
	mw := multipart.NewWriter(&mp)
	_ = mw.WriteField("key", "reports/q4.txt")
	fw, _ := mw.CreateFormFile("file", "q4.txt")
	_, _ = fw.Write([]byte("Quarterly 1PB cloud storage report!"))
	mw.Close()

	resp, err = c.Post(ts.URL+"/api/v1/upload/drive", mw.FormDataContentType(), &mp)
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("upload failed: status=%v err=%v", resp.StatusCode, err)
	}
	resp.Body.Close()

	// 3. Create share link and download via public /share/{token}
	resp, err = c.Post(ts.URL+"/api/v1/shares", "application/json", strings.NewReader(`{"bucket":"drive","key":"reports/q4.txt","ttl_hours":24}`))
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("create share failed: status=%v err=%v", resp.StatusCode, err)
	}
	var link storage.ShareLink
	_ = json.NewDecoder(resp.Body).Decode(&link)
	resp.Body.Close()

	resp, err = c.Get(ts.URL + "/share/" + link.Token)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("public share download failed: status=%v err=%v", resp.StatusCode, err)
	}
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(got) != "Quarterly 1PB cloud storage report!" {
		t.Fatalf("share payload mismatch: %q", string(got))
	}

	// 4. Test 1 PB Planner endpoint
	resp, err = c.Post(ts.URL+"/api/v1/plan", "application/json", strings.NewReader(`{"target_usable_gb":1000000,"data_shards":16,"parity_shards":4}`))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("plan endpoint failed: status=%v err=%v", resp.StatusCode, err)
	}
	planRaw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(planRaw), "provision-volumes") && !strings.Contains(string(planRaw), "Reed-Solomon") {
		t.Fatalf("unexpected plan response: %s", planRaw)
	}

	// 5. Test Bit-Rot injection -> Scrub -> Heal via API
	resp, err = c.Post(ts.URL+"/api/v1/volumes/vol-01/bitrot", "application/json", nil)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("bitrot endpoint failed: status=%v err=%v", resp.StatusCode, err)
	}
	resp.Body.Close()

	resp, err = c.Post(ts.URL+"/api/v1/pool/scrub", "application/json", nil)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("scrub endpoint failed: status=%v err=%v", resp.StatusCode, err)
	}
	var scrubRep storage.ScrubReport
	_ = json.NewDecoder(resp.Body).Decode(&scrubRep)
	resp.Body.Close()
	if scrubRep.Healthy || scrubRep.CorruptedShards == 0 {
		t.Fatalf("expected corrupted shard detected, got %+v", scrubRep)
	}

	resp, err = c.Post(ts.URL+"/api/v1/pool/heal", "application/json", nil)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("heal endpoint failed: status=%v err=%v", resp.StatusCode, err)
	}
	var healRep storage.HealReport
	_ = json.NewDecoder(resp.Body).Decode(&healRep)
	resp.Body.Close()
	if healRep.ShardsRebuilt == 0 {
		t.Fatalf("expected healed shards, got %+v", healRep)
	}
}
