package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"image/color"
	"io"
	"net/http"
	"strings"
	"testing"
)

func verifyUploadTest(t *testing.T, a *uploadTestApp, id string) (int, string, uploadTask) {
	t.Helper()
	response, body := a.request(t, http.MethodPost, "/api/uploads/"+id+"/verify", []byte("{}"))
	var result struct {
		State string     `json:"state"`
		Task  uploadTask `json:"task"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, result.State, result.Task
}

func TestUploadVerificationReadsS3BeyondWaitingTask(t *testing.T) {
	fake := newFakeS3(t, "family")
	a := newUploadTestApp(t, fake)
	data := uploadTestJPEG(t, color.RGBA{40, 110, 180, 255})
	p := a.prepare(t, "s3-1", "cloud.jpg", len(data))
	request, _ := http.NewRequest(http.MethodPut, p.URL, bytes.NewReader(data))
	for name, value := range p.Headers {
		request.Header.Set(name, value)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 200 {
		t.Fatal(response.StatusCode)
	}
	_, body := a.request(t, http.MethodGet, "/api/uploads/"+p.Task.ID, nil)
	var before struct {
		Task uploadTask `json:"task"`
	}
	json.Unmarshal(body, &before)
	if before.Task.Saved || before.Task.Phase != "waiting" {
		t.Fatal("S3 transmission was already confirmed")
	}
	code, state, current := verifyUploadTest(t, a, p.Task.ID)
	if code != 200 || state != "saved" || !current.Saved {
		t.Fatalf("verification %d %s %+v", code, state, current)
	}
	if a.wait(t, p.Task.ID).Phase != "done" {
		t.Fatal("S3 photo did not finish")
	}
	code, state, _ = verifyUploadTest(t, a, p.Task.ID)
	if code != 200 || state != "saved" {
		t.Fatal("repeat verification lost saved fact")
	}
}

func TestUploadVerificationSeparatesS3AbsenceFromOutage(t *testing.T) {
	fake := newFakeS3(t, "family")
	a := newUploadTestApp(t, fake)
	p := a.prepare(t, "s3-1", "missing.jpg", 10)
	code, state, current := verifyUploadTest(t, a, p.Task.ID)
	if code != 200 || state != "absent" || current.Saved || !current.TransferRetryable {
		t.Fatalf("absence %d %s %+v", code, state, current)
	}
	fake.setDown(true)
	code, state, _ = verifyUploadTest(t, a, p.Task.ID)
	if code != 502 || state == "absent" {
		t.Fatalf("outage was treated as absence: %d %s", code, state)
	}
	fake.setDown(false)
	code, state, _ = verifyUploadTest(t, a, p.Task.ID)
	if code != 200 || state != "absent" {
		t.Fatal("failed verification poisoned task")
	}
}

func TestUploadVerificationKeepsS3CollisionDistinctFromCompletion(t *testing.T) {
	fake := newFakeS3(t, "family")
	a := newUploadTestApp(t, fake)
	p := a.prepare(t, "s3-1", "collision.jpg", 10)
	fake.put("collision.jpg", []byte("other owner"))
	code, state, current := verifyUploadTest(t, a, p.Task.ID)
	if code != 200 || state != "skipped" || current.Saved || current.Phase != "skipped" {
		t.Fatalf("collision %d %s %+v", code, state, current)
	}
}

func TestUploadStreamInterruptionAllowsNewTransferAndPublishesNoPartialFile(t *testing.T) {
	f := newFakeS3(t, "family")
	a := newUploadTestApp(t, f)
	data := uploadTestJPEG(t, color.RGBA{80, 180, 40, 255})
	p := a.prepare(t, "s3-1", "interrupted.jpg", len(data))
	reader, writer := io.Pipe()
	request, _ := http.NewRequest(http.MethodPut, p.URL, reader)
	request.ContentLength = int64(len(data))
	for name, value := range p.Headers {
		request.Header.Set(name, value)
	}
	go func() { _, _ = writer.Write(data[:len(data)/2]); _ = writer.Close() }()
	response, _ := http.DefaultClient.Do(request)
	if response != nil {
		response.Body.Close()
	}
	code, state, task := verifyUploadTest(t, a, p.Task.ID)
	if code != 200 || state != "absent" || task.Saved || !task.TransferRetryable {
		t.Fatalf("partial object verification %d %s %+v", code, state, task)
	}
	next := a.prepare(t, "s3-1", "interrupted.jpg", len(data))
	if putUpload(t, next.URL, next.Headers, data) != 200 {
		t.Fatal("retry transfer failed")
	}
	verifyUploadTest(t, a, next.Task.ID)
	if a.wait(t, next.Task.ID).Phase != "done" {
		t.Fatal("retry processing failed")
	}
	f.mu.Lock()
	stored := f.objects["interrupted.jpg"]
	f.mu.Unlock()
	if !bytes.Equal(stored, data) {
		t.Fatal("recovered original mismatch")
	}
}

func TestUploadVerificationRejectsInvalidS3ImageFromGallery(t *testing.T) {
	f := newFakeS3(t, "family")
	a := newUploadTestApp(t, f)
	data := []byte("not a jpeg")
	p := a.prepare(t, "s3-1", "invalid.jpg", len(data))
	if putUpload(t, p.URL, p.Headers, data) != 200 {
		t.Fatal("fixture rejected storage write")
	}
	verifyUploadTest(t, a, p.Task.ID)
	current := a.wait(t, p.Task.ID)
	if current.Phase != "error" || !current.Saved || current.TransferRetryable || current.Retryable {
		t.Fatalf("invalid image %+v", current)
	}
	if n, _ := a.store.countOK(); n != 0 {
		t.Fatal("malformed image entered the gallery")
	}
}

func TestUploadVerificationUsesAuthenticationAndSameOriginJSON(t *testing.T) {
	a := newUploadTestApp(t, nil)
	for _, scenario := range []struct {
		cookie       bool
		origin, kind string
		status       int
	}{
		{false, "", "application/json", 401}, {true, "https://other.example", "application/json", 403},
		{true, "", "application/x-www-form-urlencoded", 415}, {true, "", "application/json", 404},
	} {
		request, _ := http.NewRequest(http.MethodPost, a.server.URL+"/api/uploads/missing/verify", strings.NewReader("{}"))
		if scenario.cookie {
			request.AddCookie(a.cookie)
		}
		request.Header.Set("Origin", scenario.origin)
		request.Header.Set("Content-Type", scenario.kind)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != scenario.status {
			t.Fatalf("scenario %+v got %d", scenario, response.StatusCode)
		}
	}
}

func TestS3UploadShowsCachedPixelRejectionAfterOriginalSaved(t *testing.T) {
	fake := newFakeS3(t, "family")
	a := newUploadTestApp(t, fake)
	data := uploadTestJPEG(t, color.RGBA{40, 110, 180, 255})
	// An oversized SOF is rejected from the header before allocating pixels.
	sof := bytes.Index(data, []byte{0xff, 0xc0})
	if sof < 0 {
		t.Fatal("missing JPEG frame")
	}
	binary.BigEndian.PutUint16(data[sof+5:sof+7], 1001)
	binary.BigEndian.PutUint16(data[sof+7:sof+9], 1000)
	p := a.prepare(t, "s3-1", "too-large.jpg", len(data))
	request, err := http.NewRequest(http.MethodPut, p.URL, bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range p.Headers {
		request.Header.Set(name, value)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatal(response.StatusCode)
	}
	// The storage event can finish before the browser confirms the upload.
	key := a.scanner.sources.match("family", "too-large.jpg")[0].key
	rejected := a.scanner.photos.SyncKey(context.Background(), key)
	if !rejected.Invalid || rejected.Err == nil {
		t.Fatalf("storage processing: %+v", rejected)
	}
	code, state, _ := verifyUploadTest(t, a, p.Task.ID)
	if code != 200 || state != "saved" {
		t.Fatalf("verification %d %s", code, state)
	}
	task := a.wait(t, p.Task.ID)
	if !task.Saved || task.Retryable || task.Phase != "error" ||
		!strings.Contains(task.Message, "1001000 像素") || !strings.Contains(task.Message, "1000000 像素上限") {
		t.Fatalf("wrong upload rejection: %+v", task)
	}
}
