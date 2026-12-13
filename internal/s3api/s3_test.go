package s3api

import (
	"bytes"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"petavault/internal/storage"
)

func TestS3CompatibilityEndToEnd(t *testing.T) {
	eng, err := storage.InitPool(storage.InitOptions{
		RootDir:          t.TempDir(),
		TargetCapacityGB: 1_000_000,
		DataShards:       4,
		ParityShards:     2,
		VolumeCount:      6,
		Compression:      true,
		Encryption:       true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	ts := httptest.NewServer(NewHandler(eng))
	defer ts.Close()
	client := ts.Client()

	// 1. CreateBucket
	req, _ := http.NewRequest(http.MethodPut, ts.URL+"/archive", nil)
	resp, err := client.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("CreateBucket: status=%v err=%v", resp.StatusCode, err)
	}
	resp.Body.Close()

	// 2. ListBuckets
	resp, err = client.Get(ts.URL + "/")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("ListBuckets: err=%v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), "<Name>archive</Name>") {
		t.Fatalf("expected bucket in ListBuckets XML: %s", body)
	}

	// 3. PutObject
	payload := "Hello from 1PB S3-compatible PetaVault storage!"
	req, _ = http.NewRequest(http.MethodPut, ts.URL+"/archive/2026/hello.txt", strings.NewReader(payload))
	req.Header.Set("Content-Type", "text/plain")
	resp, err = client.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK || resp.Header.Get("ETag") == "" {
		t.Fatalf("PutObject failed: status=%v etag=%q err=%v", resp.StatusCode, resp.Header.Get("ETag"), err)
	}
	resp.Body.Close()

	// 4. GetObject with Range
	req, _ = http.NewRequest(http.MethodGet, ts.URL+"/archive/2026/hello.txt", nil)
	req.Header.Set("Range", "bytes=0-4")
	resp, err = client.Do(req)
	if err != nil || resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("Range GetObject failed: status=%v err=%v", resp.StatusCode, err)
	}
	gotRange, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(gotRange) != "Hello" {
		t.Fatalf("expected 'Hello', got %q", string(gotRange))
	}

	// 5. CopyObject
	req, _ = http.NewRequest(http.MethodPut, ts.URL+"/archive/2026/hello-copy.txt", nil)
	req.Header.Set("X-Amz-Copy-Source", "/archive/2026/hello.txt")
	resp, err = client.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("CopyObject failed: status=%v err=%v", resp.StatusCode, err)
	}
	resp.Body.Close()

	// 6. Multipart Upload
	resp, err = client.Post(ts.URL+"/archive/big.bin?uploads", "application/octet-stream", nil)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("InitMultipart failed: err=%v", err)
	}
	var initRes initMultipartResult
	_ = xml.NewDecoder(resp.Body).Decode(&initRes)
	resp.Body.Close()

	part1 := bytes.Repeat([]byte("A"), 2048)
	part2 := bytes.Repeat([]byte("B"), 2048)
	for idx, p := range [][]byte{part1, part2} {
		u := ts.URL + "/archive/big.bin?uploadId=" + initRes.UploadId + "&partNumber=" + string(rune('1'+idx))
		req, _ = http.NewRequest(http.MethodPut, u, bytes.NewReader(p))
		resp, err = client.Do(req)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("UploadPart %d failed: status=%v err=%v", idx+1, resp.StatusCode, err)
		}
		resp.Body.Close()
	}

	resp, err = client.Post(ts.URL+"/archive/big.bin?uploadId="+initRes.UploadId, "application/xml", nil)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("CompleteMultipart failed: status=%v err=%v", resp.StatusCode, err)
	}
	resp.Body.Close()

	resp, err = client.Get(ts.URL + "/archive/big.bin")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GetObject multipart failed: err=%v", err)
	}
	gotMP, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !bytes.Equal(gotMP, append(part1, part2...)) {
		t.Fatalf("multipart payload mismatch: got %d bytes", len(gotMP))
	}

	// 7. ListObjectsV2 with delimiter
	resp, err = client.Get(ts.URL + "/archive?list-type=2&delimiter=/")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("ListObjectsV2 failed: err=%v", err)
	}
	listBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(listBody), "<Prefix>2026/</Prefix>") || !strings.Contains(string(listBody), "<Key>big.bin</Key>") {
		t.Fatalf("unexpected ListObjectsV2 XML: %s", listBody)
	}
}
