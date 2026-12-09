package rest

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"hash"
	"io"
	"net/http"
	"reflect"

	"github.com/alrusov/jsonw"
	"github.com/alrusov/log"
	path "github.com/alrusov/rest/v4/path"
	"github.com/alrusov/stdhttp"
)

//----------------------------------------------------------------------------------------------------------------------------//

type (
	// Готовый ответ для кэша (Chain.CacheReadyAnswer): JSON, сжатый gzip.
	// Создается один раз при заполнении записи кэша и дальше не меняется -- общий для всех запросов этой записи
	readyAnswer struct {
		gz   []byte // JSON в gzip
		size int    // Длина JSON до сжатия -- для решения о gzip так же, как в stdhttp.WriteReply
		hash string // sha512 JSON (hex), если у цепочки FlagResponseHashed
	}

	// Результат после ResultTuner, когда готовый ответ не собран: кэшируется по-старому (объектом),
	// но тюнер уже выполнен, и reply не должен вызывать его повторно
	tunedResult struct {
		result any
		code   int
		err    error
	}

	countWriter struct {
		w io.Writer
		n int
	}
)

var (
	marshalerType = reflect.TypeFor[json.Marshaler]()
)

//----------------------------------------------------------------------------------------------------------------------------//

func (w *countWriter) Write(p []byte) (n int, err error) {
	n, err = w.w.Write(p)
	w.n += n
	return
}

//----------------------------------------------------------------------------------------------------------------------------//

func (proc *ProcOptions) withResponseHash() bool {
	return proc.Chain != nil && proc.ChainLocal.Params.Flags&path.FlagResponseHashed != 0
}

// Собрать готовый ответ из результата get. Если ответ не JSON 2xx с данными, он кэшируется по-старому (объектом).
// Если ResultTuner уже выполнен, объект возвращается в *tunedResult, и reply повторно тюнер не вызывает.
// Ошибка сериализации -- тоже объект: reply повторит сериализацию и вернет ошибку клиенту.
func (proc *ProcOptions) makeReadyAnswer(result0 any, code0 int, err0 error) (result any, code int) {
	result, code = result0, code0

	if proc.httpContentType() != stdhttp.ContentTypeJSON {
		return
	}

	res, c, err := result0, code0, err0
	tuned := false
	if proc.Info != nil && proc.Info.ResultTuner != nil {
		res, c, err = proc.Info.ResultTuner(proc, res, c, err)
		tuned = true
	}

	// Результат тюнера фиксируем отдельно: ниже err переиспользуется для ошибки сборки, а в *tunedResult нужна ошибка тюнера
	tunedRes, tunedCode, tunedErr := res, c, err

	notReady := func() (any, int) {
		if !tuned {
			return result0, code0
		}
		return &tunedResult{result: tunedRes, code: tunedCode, err: tunedErr}, tunedCode
	}

	if err != nil || c < 0 || (c != 0 && c/100 != 2) || c == http.StatusNoContent || isNilResult(res) {
		return notReady()
	}

	if c == 0 {
		c = http.StatusOK
	}

	ra, buildErr := buildReadyAnswer(res, proc.withResponseHash())
	if buildErr != nil {
		proc.LogFacility.Message(log.NOTICE, "[%d] ready answer: %s", proc.ID, buildErr)
		return notReady()
	}

	return ra, c
}

// nil и nil-срез reply превращает в 204 -- такой результат кэшируется по-старому
func isNilResult(v any) bool {
	if v == nil {
		return true
	}

	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Interface, reflect.Func, reflect.Chan:
		if rv.IsNil() {
			return true
		}
	}

	if rv.Kind() == reflect.Pointer {
		rv = rv.Elem()
	}

	return rv.Kind() == reflect.Slice && rv.IsNil()
}

//----------------------------------------------------------------------------------------------------------------------------//

// JSON пишется сразу в gzip (и в sha512): буфера во весь JSON нет
func buildReadyAnswer(data any, withHash bool) (ra *readyAnswer, err error) {
	gzBuf := new(bytes.Buffer)
	zw := gzip.NewWriter(gzBuf)

	var h hash.Hash
	var dst io.Writer = zw
	if withHash {
		h = sha512.New()
		dst = io.MultiWriter(zw, h)
	}

	cw := &countWriter{w: dst}
	bw := bufio.NewWriterSize(cw, 256*1024)

	err = writeJSON(bw, data)
	if err != nil {
		return
	}

	err = bw.Flush()
	if err != nil {
		return
	}

	err = zw.Close()
	if err != nil {
		return
	}

	gz := gzBuf.Bytes()
	if cap(gz) > len(gz)+len(gz)/4 {
		gz = bytes.Clone(gz) // запись живет до конца жизни кэша -- без запаса ёмкости
	}

	ra = &readyAnswer{
		gz:   gz,
		size: cw.n,
	}

	if withHash {
		ra.hash = hex.EncodeToString(h.Sum(nil))
	}

	return
}

// Те же байты, что jsonw.Marshal(data), но срез пишется поэлементно
func writeJSON(w io.Writer, data any) (err error) {
	v := reflect.ValueOf(data)
	for v.Kind() == reflect.Pointer && !v.IsNil() && !v.Type().Implements(marshalerType) {
		v = v.Elem()
	}

	if v.Kind() != reflect.Slice || v.IsNil() ||
		v.Type().Elem().Kind() == reflect.Uint8 || // []byte -- base64
		v.Type().Implements(marshalerType) || reflect.PointerTo(v.Type()).Implements(marshalerType) {
		var b []byte
		b, err = jsonw.Marshal(data)
		if err != nil {
			return
		}
		_, err = w.Write(b)
		return
	}

	_, err = w.Write([]byte{'['})
	if err != nil {
		return
	}

	for i := range v.Len() {
		if i > 0 {
			_, err = w.Write([]byte{','})
			if err != nil {
				return
			}
		}

		e := v.Index(i)

		var elem any
		switch e.Kind() {
		case reflect.Pointer, reflect.Interface:
			elem = e.Interface()
		default:
			elem = e.Addr().Interface() // элементы среза адресуемы: методы с указателем работают, как при Marshal всего среза
		}

		var b []byte
		b, err = jsonw.Marshal(elem)
		if err != nil {
			return
		}

		_, err = w.Write(b)
		if err != nil {
			return
		}
	}

	_, err = w.Write([]byte{']'})
	return
}

//----------------------------------------------------------------------------------------------------------------------------//

// Отдать готовый ответ: как reply + stdhttp.JSONResultWithDataHash + stdhttp.WriteReply, но без сериализации и сжатия
func (proc *ProcOptions) replyReadyAnswer(ra *readyAnswer, code int) {
	if code == 0 {
		code = http.StatusOK
	}

	contentType := stdhttp.ContentTypeJSON
	headers := proc.ExtraHeaders

	if ra.hash != "" && code/100 == 2 {
		if headers == nil {
			headers = make(map[string]string, 1)
		}
		headers[stdhttp.HTTPheaderHash] = ra.hash

		if proc.R.URL.Query().Get("hash") == ra.hash {
			proc.ExtraHeaders = headers
			proc.LogFacility.Message(log.TRACE3, `[%d] WriteReply: %d (%s), ready answer`, proc.ID, http.StatusNoContent, contentType)
			err := stdhttp.WriteReply(proc.W, proc.R, http.StatusNoContent, contentType, proc.ExtraHeaders, nil)
			if err != nil {
				proc.LogFacility.Message(log.NOTICE, "[%d] WriteReply error (client may have disconnected): %s", proc.ID, err)
			}
			return
		}
	}

	useGzip := stdhttp.UseGzip(proc.R, ra.size, &headers)
	proc.ExtraHeaders = headers

	proc.LogFacility.Message(log.TRACE3, `[%d] WriteReply: %d (%s), ready answer, gzip %t`, proc.ID, code, contentType, useGzip)

	stdhttp.WriteContentHeader(proc.W, contentType)
	for n, v := range headers {
		proc.W.Header().Set(n, v)
	}
	proc.W.WriteHeader(code)

	var err error

	if useGzip {
		_, err = proc.W.Write(ra.gz)
	} else {
		var zr *gzip.Reader
		zr, err = gzip.NewReader(bytes.NewReader(ra.gz))
		if err == nil {
			_, err = io.Copy(proc.W, zr)
		}
	}

	if err != nil {
		proc.LogFacility.Message(log.NOTICE, "[%d] WriteReply error (client may have disconnected): %s", proc.ID, err)
	}
}
