package rest

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/alrusov/jsonw"
	"github.com/alrusov/misc"
	path "github.com/alrusov/rest/v4/path"
	"github.com/alrusov/stdhttp"
)

//----------------------------------------------------------------------------------------------------------------------------//

type (
	rjInner struct {
		A int    `json:"a"`
		B string `json:"b,omitempty"`
	}

	rjElem struct {
		ID    uint64            `json:"id"`
		Name  string            `json:"name"`
		Opt   *string           `json:"opt,omitempty"`
		Time  time.Time         `json:"time"`
		Inner rjInner           `json:"inner"`
		List  []rjInner         `json:"list"`
		Map   map[string]string `json:"map,omitempty"`
		Any   any               `json:"any"`
		Bytes []byte            `json:"bytes,omitempty"`
		skip  int
	}

	rjPtrMarshaler struct{ V int }
	rjValMarshaler struct{ V int }
	rjSliceMarshal []int
)

func (m *rjPtrMarshaler) MarshalJSON() ([]byte, error) { return fmt.Appendf(nil, `"ptr-%d"`, m.V), nil }
func (m rjValMarshaler) MarshalJSON() ([]byte, error)  { return fmt.Appendf(nil, `"val-%d"`, m.V), nil }
func (m rjSliceMarshal) MarshalJSON() ([]byte, error)  { return []byte(`"slice"`), nil }

func rjElems(n int) []rjElem {
	opt := "opt <&>"
	tm := time.Date(2026, 12, 8, 17, 1, 25, 123456789, time.UTC)

	list := make([]rjElem, n)
	for i := range list {
		list[i] = rjElem{
			ID:    uint64(i),
			Name:  fmt.Sprintf("tag <%d> & \"x\"   тег", i),
			Time:  tm.Add(time.Duration(i) * time.Second),
			Inner: rjInner{A: i},
			List:  []rjInner{{A: 1, B: "b"}},
			Any:   map[string]any{"k": i, "f": 1.5},
			skip:  i,
		}
		if i%2 == 0 {
			list[i].Opt = &opt
			list[i].Map = map[string]string{"z": "1", "a": "2"}
			list[i].Bytes = []byte{1, 2, 3}
		}
	}
	return list
}

func rjCases() []struct {
	name string
	data any
} {
	elems := rjElems(5)
	ptrs := []*rjElem{&elems[0], nil, &elems[1]}

	return []struct {
		name string
		data any
	}{
		{"slice of struct", elems},
		{"pointer to slice", &elems},
		{"slice of pointers", ptrs},
		{"pointer to slice of pointers", &ptrs},
		{"empty slice", []rjElem{}},
		{"nil slice", []rjElem(nil)},
		{"slice of any", []any{1, "a<b>", nil, elems[0], &elems[1], []int{1}}},
		{"slice of slices", [][]int{{1, 2}, nil, {}}},
		{"struct", elems[0]},
		{"pointer to struct", &elems[0]},
		{"map", map[string]any{"b": 1, "a": []int{1}}},
		{"bytes", []byte("abc")},
		{"strings", []string{"<a>", "&", " "}},
		{"ptr marshaler elems", []rjPtrMarshaler{{1}, {2}}},
		{"val marshaler elems", []rjValMarshaler{{1}, {2}}},
		{"slice marshaler", rjSliceMarshal{1, 2}},
		{"pointer to slice marshaler", &rjSliceMarshal{1, 2}},
		{"int", 42},
	}
}

func forJSONLibs(t *testing.T, f func(t *testing.T)) {
	for _, std := range []bool{true, false} {
		t.Run(fmt.Sprintf("std=%t", std), func(t *testing.T) {
			jsonw.UseStd(std)
			t.Cleanup(func() { jsonw.UseStd(true) })
			f(t)
		})
	}
}

//----------------------------------------------------------------------------------------------------------------------------//

// Поэлементная сериализация дает те же байты, что jsonw.Marshal всего результата
func TestReadyAnswerWriteJSON(t *testing.T) {
	forJSONLibs(t, func(t *testing.T) {
		for _, tc := range rjCases() {
			t.Run(tc.name, func(t *testing.T) {
				expected, err := jsonw.Marshal(tc.data)
				if err != nil {
					t.Fatal(err)
				}

				var b bytes.Buffer
				err = writeJSON(&b, tc.data)
				if err != nil {
					t.Fatal(err)
				}

				if !bytes.Equal(b.Bytes(), expected) {
					t.Errorf("got\n%s\nexpected\n%s", b.Bytes(), expected)
				}
			})
		}
	})
}

//----------------------------------------------------------------------------------------------------------------------------//

type replyResult struct {
	code    int
	headers http.Header
	body    []byte
}

func rjRequest(acceptGzip bool, hash string) *http.Request {
	u := "/api/test"
	if hash != "" {
		u += "?hash=" + hash
	}
	r := httptest.NewRequest(stdhttp.MethodGET, u, nil)
	if acceptGzip {
		r.Header.Set(stdhttp.HTTPheaderAcceptEncoding, "deflate, gzip")
	}
	return r
}

func rjProc(r *http.Request, hashed bool, headers misc.StringMap) (*ProcOptions, *httptest.ResponseRecorder) {
	w := httptest.NewRecorder()
	proc := &ProcOptions{
		handler:      testAPI{},
		Info:         &Info{},
		ID:           1,
		Path:         "/api/test",
		R:            r,
		W:            w,
		LogFacility:  Log,
		ExtraHeaders: maps.Clone(headers),
	}
	if hashed {
		proc.Chain = &path.Chain{}
		proc.ChainLocal.Params.Flags = path.FlagResponseHashed
	}
	return proc, w
}

func rjResult(t *testing.T, w *httptest.ResponseRecorder) replyResult {
	res := w.Result()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}

	if res.Header.Get(stdhttp.HTTPheaderContentEncoding) == stdhttp.ContentEncodingGzip && len(body) != 0 {
		zr, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		body, err = io.ReadAll(zr)
		if err != nil {
			t.Fatal(err)
		}
	}

	return replyResult{code: res.StatusCode, headers: res.Header, body: body}
}

// Готовый ответ отдается так же, как прежний reply по объекту: код, заголовки, тело (после распаковки)
func TestReadyAnswerReply(t *testing.T) {
	data := rjElems(1000)

	j, err := jsonw.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	sha := stdhttp.JSONResultWithDataHash // только чтобы получить хэш тем же кодом
	_, _, h, err := sha(data, true, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	dataHash := h[stdhttp.HTTPheaderHash]

	tests := []struct {
		name       string
		acceptGzip bool
		hashed     bool
		hash       string
		minGzip    int
		code       int
	}{
		{"gzip", true, false, "", 0, 0},
		{"no gzip", false, false, "", 0, 0},
		{"gzip disabled", true, false, "", -1, 0},
		{"below gzip size", true, false, "", len(j) + 1, 0},
		{"hashed", true, true, "", 0, 0},
		{"hashed other hash", false, true, "abc", 0, 0},
		{"hashed same hash", true, true, dataHash, 0, 0},
		{"code 206", true, true, "", 0, http.StatusPartialContent},
	}

	forJSONLibs(t, func(t *testing.T) {
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				stdhttp.SetMinSizeForGzip(tc.minGzip)
				t.Cleanup(func() { stdhttp.SetMinSizeForGzip(0) })

				headers := misc.StringMap{"X-Extra": "1"}

				proc, w := rjProc(rjRequest(tc.acceptGzip, tc.hash), tc.hashed, headers)
				proc.reply(data, tc.code, nil)
				expected := rjResult(t, w)

				proc, w = rjProc(rjRequest(tc.acceptGzip, tc.hash), tc.hashed, headers)
				result, code := proc.makeReadyAnswer(data, tc.code, nil)
				if _, ok := result.(*readyAnswer); !ok {
					t.Fatalf("result is %T, expected %T", result, &readyAnswer{})
				}
				proc.reply(result, code, nil)
				got := rjResult(t, w)

				if got.code != expected.code {
					t.Errorf("code: got %d, expected %d", got.code, expected.code)
				}

				for _, n := range []string{"Content-Type", stdhttp.HTTPheaderContentEncoding, stdhttp.HTTPheaderHash, "X-Extra"} {
					if got.headers.Get(n) != expected.headers.Get(n) {
						t.Errorf("%s: got %q, expected %q", n, got.headers.Get(n), expected.headers.Get(n))
					}
				}

				if expected.code != http.StatusNoContent && !bytes.Equal(got.body, expected.body) {
					t.Errorf("body differs: got %d bytes, expected %d bytes", len(got.body), len(expected.body))
				}
			})
		}
	})
}

// Не JSON 2xx с данными -- результат остается объектом и кэшируется по-старому
func TestReadyAnswerNotApplicable(t *testing.T) {
	tests := []struct {
		name   string
		result any
		code   int
		err    error
		ct     string
	}{
		{"nil", nil, 0, nil, ""},
		{"nil slice", []int(nil), 0, nil, ""},
		{"pointer to nil slice", new([]int), 0, nil, ""},
		{"no content", []int{1}, http.StatusNoContent, nil, ""},
		{"ready bytes", []byte("x"), -http.StatusOK, nil, ""},
		{"not 2xx", []int{1}, http.StatusAccepted + 100, nil, ""},
		{"error", []int{1}, 0, fmt.Errorf("x"), ""},
		{"not json", []byte("x"), 0, nil, stdhttp.ContentTypeText},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			proc, _ := rjProc(rjRequest(true, ""), false, nil)
			if tc.ct != "" {
				proc.Chain = &path.Chain{}
				proc.ChainLocal.Params.Response.ContentType = tc.ct
			}

			result, code := proc.makeReadyAnswer(tc.result, tc.code, tc.err)
			if _, ok := result.(*readyAnswer); ok {
				t.Fatalf("got ready answer")
			}
			if code != tc.code {
				t.Errorf("code: got %d, expected %d", code, tc.code)
			}
		})
	}
}

//----------------------------------------------------------------------------------------------------------------------------//

// Через кэш: заполнивший и ожидающие получают один готовый ответ, ResultTuner -- один раз
func TestReadyAnswerCache(t *testing.T) {
	useTestCache(t)

	data := rjElems(100)
	started := make(chan struct{})
	release := make(chan struct{})

	var mu sync.Mutex
	calls, tunes := 0, 0

	info := &Info{
		Before: func(proc *ProcOptions) (result any, code int, err error) {
			mu.Lock()
			calls++
			first := calls == 1
			mu.Unlock()
			if first {
				close(started)
				<-release
			}
			return data, 0, nil
		},
		ResultTuner: func(proc *ProcOptions, result0 any, code0 int, err0 error) (result any, code int, err error) {
			mu.Lock()
			tunes++
			mu.Unlock()
			proc.ExtraHeaders["X-Tuned"] = "1"
			return result0, code0, err0
		},
	}

	get := func() (any, int, misc.StringMap) {
		proc := newCachedProc(info, "a", "")
		proc.LogFacility = Log
		proc.ChainLocal.CacheReadyAnswer = true
		result, code, err := proc.Get()
		if err != nil {
			t.Error(err)
		}
		return result, code, proc.ExtraHeaders
	}

	type res struct {
		result  any
		code    int
		headers misc.StringMap
	}
	out := make(chan res, 3)

	go func() { r, c, h := get(); out <- res{r, c, h} }()
	<-started
	for range 2 {
		go func() { r, c, h := get(); out <- res{r, c, h} }()
	}
	time.Sleep(50 * time.Millisecond)
	close(release)

	var first *readyAnswer
	for range 3 {
		r := <-out
		ra, ok := r.result.(*readyAnswer)
		if !ok {
			t.Fatalf("result is %T, expected %T", r.result, ra)
		}
		if first == nil {
			first = ra
		} else if ra != first {
			t.Errorf("different ready answers")
		}
		if r.code != http.StatusOK {
			t.Errorf("code: got %d, expected %d", r.code, http.StatusOK)
		}
		if r.headers["X-Tuned"] != "1" {
			t.Errorf("headers set by ResultTuner are lost: %v", r.headers)
		}
	}

	if calls != 1 || tunes != 1 {
		t.Errorf("got %d calls and %d tunes, expected 1 and 1", calls, tunes)
	}

	zr, err := gzip.NewReader(bytes.NewReader(first.gz))
	if err != nil {
		t.Fatal(err)
	}
	j, _ := io.ReadAll(zr)
	expected, _ := jsonw.Marshal(data)
	if !bytes.Equal(j, expected) || first.size != len(expected) {
		t.Errorf("cached JSON differs from Marshal")
	}
}

//----------------------------------------------------------------------------------------------------------------------------//

// Пик памяти: прежняя отдача (Marshal + gzip на каждый ответ) против сборки готового ответа один раз.
// go test -run - -bench ReadyAnswer -benchmem
func BenchmarkReadyAnswer(b *testing.B) {
	const n = 1_000_000
	data := rjElems(n)

	for _, std := range []bool{true, false} {
		jsonw.UseStd(std)

		b.Run(fmt.Sprintf("std=%t/marshal+gzip", std), func(b *testing.B) {
			for b.Loop() {
				j, _, _, err := stdhttp.JSONResultWithDataHash(data, true, "", nil)
				if err != nil {
					b.Fatal(err)
				}
				gz, err := misc.GzipPack(bytes.NewReader(j))
				if err != nil {
					b.Fatal(err)
				}
				b.ReportMetric(float64(len(j))/(1<<20), "json-MB")
				b.ReportMetric(float64(gz.Len())/(1<<20), "gz-MB")
			}
			reportPeak(b)
		})

		b.Run(fmt.Sprintf("std=%t/ready", std), func(b *testing.B) {
			for b.Loop() {
				ra, err := buildReadyAnswer(data, true)
				if err != nil {
					b.Fatal(err)
				}
				b.ReportMetric(float64(ra.size)/(1<<20), "json-MB")
				b.ReportMetric(float64(len(ra.gz))/(1<<20), "gz-MB")
			}
			reportPeak(b)
		})
	}

	jsonw.UseStd(true)
}

// Грубая оценка пика: HeapSys -- куча, взятая у ОС. Сравнимо, только если каждый вариант идет отдельным процессом (-bench с полным именем)
func reportPeak(b *testing.B) {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	b.ReportMetric(float64(m.HeapSys)/(1<<20), "heapsys-MB")
}

//----------------------------------------------------------------------------------------------------------------------------//

// Ответ не стал готовым после ResultTuner: тюнер выполняется один раз на запись, ответ клиенту тот же, что без режима
func TestReadyAnswerTunerOnce(t *testing.T) {
	tests := []struct {
		name string
		tune func(result any, code int) (any, int, error)
	}{
		{"nil slice", func(result any, code int) (any, int, error) { return []int(nil), 0, nil }},
		{"no content", func(result any, code int) (any, int, error) { return result, http.StatusNoContent, nil }},
		{"tuner error", func(result any, code int) (any, int, error) { return nil, http.StatusBadRequest, fmt.Errorf("bad") }},
		{"not 2xx", func(result any, code int) (any, int, error) { return result, http.StatusAccepted + 100, nil }},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			run := func(ready bool) (statuses []int, bodies []string, tunes int) {
				useTestCache(t)

				info := &Info{
					Before: func(proc *ProcOptions) (any, int, error) { return rjElems(3), 0, nil },
					ResultTuner: func(proc *ProcOptions, result0 any, code0 int, err0 error) (any, int, error) {
						tunes++
						if err0 != nil {
							return result0, code0, err0
						}
						return tc.tune(result0, code0)
					},
				}

				for range 2 {
					proc := newCachedProc(info, "a", "")
					proc.LogFacility = Log
					proc.ChainLocal.CacheReadyAnswer = ready
					w := httptest.NewRecorder()
					proc.W = w

					result, code, err := proc.Get()
					proc.reply(result, code, err)

					statuses = append(statuses, w.Code)
					bodies = append(bodies, w.Body.String())
				}
				return
			}

			s0, b0, t0 := run(false)
			s1, b1, t1 := run(true)

			if fmt.Sprint(s0, b0) != fmt.Sprint(s1, b1) {
				t.Errorf("reply differs: got %v %q, expected %v %q", s1, b1, s0, b0)
			}
			// без режима тюнер вызывается на каждый ответ, с режимом -- один раз на запись
			if t0 != 2 || t1 != 1 {
				t.Errorf("tunes: got %d (ready) and %d (plain), expected 1 and 2", t1, t0)
			}
		})
	}
}

//----------------------------------------------------------------------------------------------------------------------------//

// Ошибка сборки готового ответа не подменяет в *tunedResult результат тюнера: err остается ошибкой тюнера (здесь nil)
func TestReadyAnswerTunedResultKeepsTunerError(t *testing.T) {
	proc := newCachedProc(&Info{
		ResultTuner: func(proc *ProcOptions, result0 any, code0 int, err0 error) (any, int, error) {
			return make(chan int), http.StatusOK, nil // JSON из канала не собирается
		},
	}, "a", "")
	proc.LogFacility = Log

	result, code := proc.makeReadyAnswer(rjElems(1), 0, nil)

	tr, ok := result.(*tunedResult)
	if !ok {
		t.Fatalf("got %T, expected *tunedResult", result)
	}
	if tr.err != nil {
		t.Errorf("tunedResult.err: got %v, expected nil (ошибка тюнера, не сборки)", tr.err)
	}
	if tr.code != http.StatusOK || code != http.StatusOK {
		t.Errorf("code: got %d/%d, expected %d", tr.code, code, http.StatusOK)
	}
}
