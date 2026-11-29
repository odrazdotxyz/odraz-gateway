//go:build integration

// Archiving through the API against real servers: archive-companion/testenv/seed.sh starts them and prints the
// variables. A server is used if its variables are set; the target is the S3 bucket. The test writes only in a
// folder of its own and in /.odraz.
package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"math/rand"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

func env(t *testing.T, names ...string) []string {
	t.Helper()
	out := make([]string, len(names))
	for i, n := range names {
		if out[i] = os.Getenv(n); out[i] == "" {
			t.Skipf("%s not set", n)
		}
	}
	return out
}

func TestArchiveThroughTheAPIFromOpenCloud(t *testing.T) {
	v := env(t, "ODRAZ_TEST_OPENCLOUD_URL", "ODRAZ_TEST_OPENCLOUD_USER", "ODRAZ_TEST_OPENCLOUD_TOKEN")
	apiRoundTrip(t, Backend{ID: "server", Vendor: "opencloud", URL: v[0], Insecure: true}, v[1], v[2])
}

func TestArchiveThroughTheAPIFromNextcloud(t *testing.T) {
	v := env(t, "ODRAZ_TEST_NEXTCLOUD_URL", "ODRAZ_TEST_NEXTCLOUD_USER", "ODRAZ_TEST_NEXTCLOUD_PASSWORD")
	apiRoundTrip(t, Backend{ID: "server", Vendor: "nextcloud", URL: v[0]}, v[1], v[2])
}

type apiClient struct {
	t    *testing.T
	base string
	http *http.Client
}

func (c apiClient) do(method, path string, body []byte) (int, []byte) {
	c.t.Helper()
	req, err := http.NewRequest(method, c.base+path, bytes.NewReader(body))
	if err != nil {
		c.t.Fatal(err)
	}
	req.Header.Set("X-Requested-With", "odraz")
	resp, err := c.http.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		c.t.Fatal(err)
	}
	return resp.StatusCode, data
}

// ok does a request that must succeed and decodes its answer into out.
func (c apiClient) ok(method, path string, in, out any) []byte {
	c.t.Helper()
	var body []byte
	switch v := in.(type) {
	case nil:
	case []byte:
		body = v
	default:
		var err error
		if body, err = json.Marshal(v); err != nil {
			c.t.Fatal(err)
		}
	}
	code, data := c.do(method, path, body)
	if code >= 300 {
		c.t.Fatalf("%s %s: %d %s", method, path, code, data)
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			c.t.Fatalf("%s %s: %v: %s", method, path, err, data)
		}
	}
	return data
}

// job runs a job whose items must all succeed.
func (c apiClient) job(kind string, items ...map[string]any) jobReply {
	c.t.Helper()
	j := c.finished(kind, items...)
	for _, it := range j.Items {
		if it.State != "done" {
			c.t.Fatalf("%s %s%s: %s %s", kind, it.Path, it.ID, it.Code, it.Error)
		}
	}
	return j
}

// finished runs a job to its end, however its items end.
func (c apiClient) finished(kind string, items ...map[string]any) jobReply {
	c.t.Helper()
	var j jobReply
	c.ok("POST", jobsPath, map[string]any{"kind": kind, "items": items}, &j)
	for deadline := time.Now().Add(4 * time.Minute); j.State != "done"; {
		if time.Now().After(deadline) || j.State == "cancelled" {
			c.t.Fatalf("%s did not finish: %+v", kind, j)
		}
		time.Sleep(200 * time.Millisecond)
		c.ok("GET", jobsPath+"/"+j.ID, nil, &j)
	}
	return j
}

func apiRoundTrip(t *testing.T, be Backend, user, secret string) {
	v := env(t, "ODRAZ_TEST_S3_ENDPOINT", "ODRAZ_TEST_S3_BUCKET", "ODRAZ_TEST_S3_KEY", "ODRAZ_TEST_S3_SECRET")
	gw := New(Config{Backends: []Backend{be}, Archive: ArchiveConfig{AllowPrivate: true}, Limits: Limits{APIPerMinute: -1, AuthPerMinute: -1}})
	srv := httptest.NewServer(gw.Handler())
	t.Cleanup(srv.Close)
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	c := apiClient{t, srv.URL, &http.Client{Jar: jar}}
	c.ok("POST", "/auth/apptoken", map[string]string{"backend": be.ID, "username": user, "token": secret}, nil)

	var drives struct{ Drives []driveJSON }
	c.ok("GET", "/api/v1/drives", nil, &drives)
	drive := ""
	for _, d := range drives.Drives {
		if d.Kind == "personal" {
			drive = d.ID
		}
	}
	if drive == "" {
		t.Fatalf("no personal drive: %+v", drives)
	}
	q := func(path string) string {
		return "?acct=" + be.ID + "&drive=" + url.QueryEscape(drive) + "&path=" + url.QueryEscape(path)
	}
	region := os.Getenv("ODRAZ_TEST_S3_REGION")
	c.ok("PUT", targetPath, map[string]any{"endpoint": v[0], "bucket": v[1], "region": region, "prefix": fmt.Sprintf("gateway-it-%d", rand.Int63()),
		"accessKeyId": v[2], "secretAccessKey": v[3]}, nil)
	c.ok("POST", targetPath+"/check", nil, nil)

	manifest := "/api/v1/file" + q("/.odraz/manifest.json")
	hadManifest, _ := c.do("GET", manifest, nil)
	folder := fmt.Sprintf("/archive-test-%d", rand.Int63())
	c.ok("POST", "/api/v1/mkdir"+q(folder+"/Köln 日本"), nil, nil)
	var ids []string
	t.Cleanup(func() {
		for _, id := range ids {
			c.do("DELETE", "/api/v1/entry"+q("/.odraz/archive/photos/"+id+".json"), nil)
			c.do("DELETE", "/api/v1/entry"+q("/.odraz/archive/photos/"+id+".jpg"), nil)
		}
		c.do("DELETE", "/api/v1/entry"+q(folder)+"&recursive=1", nil)
		if hadManifest == http.StatusNotFound {
			c.do("DELETE", "/api/v1/entry"+q("/.odraz/manifest.json"), nil)
		}
	})

	img := image.NewRGBA(image.Rect(0, 0, 900, 600))
	for y := range 600 {
		for x := range 900 {
			img.SetRGBA(x, y, color.RGBA{byte(x), byte(y), byte(x ^ y), 255})
		}
	}
	var photoData bytes.Buffer
	if err := jpeg.Encode(&photoData, img, nil); err != nil {
		t.Fatal(err)
	}
	video := make([]byte, 40<<20)
	rand.New(rand.NewSource(1)).Read(video)
	contents := map[string][]byte{folder + "/Köln 日本/Bild Ü +%#.jpg": photoData.Bytes(), folder + "/clip.mp4": video}
	var items []map[string]any
	for path, data := range contents {
		c.ok("PUT", "/api/v1/file"+q(path), data, nil)
		items = append(items, map[string]any{"acct": be.ID, "drive": drive, "path": path})
	}
	archived := map[string]string{} // path -> id
	for _, it := range c.job("archive", items...).Items {
		id, _ := it.Result["id"].(string)
		archived[it.Path], ids = id, append(ids, id)
		if code, _ := c.do("GET", "/api/v1/file"+q(it.Path), nil); code != http.StatusNotFound {
			t.Fatalf("%s is still there: %d", it.Path, code)
		}
	}

	var list itemsReply
	c.ok("GET", itemsPath, nil, &list)
	mine := 0
	for _, it := range list.Items {
		if strings.HasPrefix(it.OriginalPath, folder) {
			mine++
			if !it.Connected || (it.Kind == "image" && it.Placeholder) {
				t.Errorf("item: %+v", it)
			}
			thumb := c.ok("GET", thumbPath+"?acct="+be.ID+"&drive="+url.QueryEscape(drive)+"&id="+it.ID, nil, nil)
			if _, err := jpeg.Decode(bytes.NewReader(thumb)); err != nil {
				t.Errorf("thumbnail of %s: %v", it.OriginalPath, err)
			}
		}
	}
	if mine != 2 || len(list.Errors) != 0 || len(list.Targets) != 1 {
		t.Fatalf("list: %+v", list)
	}

	// A lost record comes back from the target.
	photo, clip := folder+"/Köln 日本/Bild Ü +%#.jpg", folder+"/clip.mp4"
	c.ok("DELETE", "/api/v1/entry"+q("/.odraz/archive/photos/"+archived[photo]+".json"), nil, nil)
	if got := c.job("rescan", map[string]any{"acct": be.ID, "drive": drive}).Items[0].Result["rebuilt"]; got != float64(1) {
		t.Fatalf("rebuilt %v", got)
	}
	item := func(id string, keepsFile bool) map[string]any {
		return map[string]any{"acct": be.ID, "drive": drive, "id": id, "keepsFile": keepsFile}
	}
	plain := func(id string) map[string]any { return map[string]any{"acct": be.ID, "drive": drive, "id": id} }
	// listed says where each item of this test is on the server, by id.
	listed := func() map[string]string {
		var list itemsReply
		c.ok("GET", itemsPath, nil, &list)
		out := map[string]string{}
		for _, it := range list.Items {
			if strings.HasPrefix(it.OriginalPath, folder) {
				if it.OnServer != (it.ServerPath != "") {
					t.Errorf("item: %+v", it)
				}
				out[it.ID] = it.ServerPath
			}
		}
		return out
	}
	// A delete that expects a file that is not there deletes nothing.
	j := c.finished("delete", item(archived[clip], true))
	if it := j.Items[0]; it.State != "failed" || it.Code != "file_gone" {
		t.Fatalf("delete of an archived item, keeping its file: %+v", it)
	}
	if _, ok := listed()[archived[clip]]; !ok {
		t.Fatal("the item was deleted")
	}
	c.job("restore", plain(archived[photo]))
	if got := c.ok("GET", "/api/v1/file"+q(photo), nil, nil); !bytes.Equal(got, contents[photo]) {
		t.Fatal("the restored photo differs")
	}
	time.Sleep(5 * time.Second) // a server may still change the file after the upload
	if got := listed(); len(got) != 2 || got[archived[photo]] != photo || got[archived[clip]] != "" {
		t.Fatalf("after the restore: %v", got)
	}
	c.job("delete", item(archived[photo], true))
	if got := c.ok("GET", "/api/v1/file"+q(photo), nil, nil); !bytes.Equal(got, contents[photo]) {
		t.Fatal("deleting the backup touched the file")
	}
	c.job("delete", plain(archived[clip]))
	if got := listed(); len(got) != 0 {
		t.Fatalf("still listed: %v", got)
	}
	// The video again, so that a large file is restored too, and then archived again without an upload.
	c.ok("PUT", "/api/v1/file"+q(clip), video, nil)
	clipItem := map[string]any{"acct": be.ID, "drive": drive, "path": clip}
	id, _ := c.job("archive", clipItem).Items[0].Result["id"].(string)
	ids = append(ids, id)
	c.job("restore", plain(id))
	if got := c.ok("GET", "/api/v1/file"+q(clip), nil, nil); !bytes.Equal(got, video) {
		t.Fatal("the restored video differs")
	}
	time.Sleep(5 * time.Second)
	if got := listed()[id]; got != clip {
		t.Fatalf("the video is on the server at %q", got)
	}
	if again, _ := c.job("archive", clipItem).Items[0].Result["id"].(string); again != id {
		t.Fatalf("archived again as %q, was %q", again, id)
	}
	if got, ok := listed()[id]; !ok || got != "" {
		t.Fatalf("after archiving again: %q %v", got, ok)
	}
	c.job("delete", plain(id))
}
