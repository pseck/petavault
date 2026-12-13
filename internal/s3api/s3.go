package s3api

import (
	"bytes"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"petavault/internal/storage"
)

const s3XMLNS = "http://s3.amazonaws.com/doc/2006-03-01/"

type multipartUpload struct {
	ID          string
	Bucket      string
	Key         string
	ContentType string
	Dir         string
	Parts       map[int]string // partNumber -> temp file path
	CreatedAt   time.Time
}

// Handler implements an S3-compatible HTTP XML Object Storage endpoint backed by storage.Engine.
type Handler struct {
	engine  *storage.Engine
	mpMu    sync.Mutex
	uploads map[string]*multipartUpload
}

// NewHandler creates a new S3-compatible HTTP handler.
func NewHandler(engine *storage.Engine) *Handler {
	return &Handler{
		engine:  engine,
		uploads: make(map[string]*multipartUpload),
	}
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !h.checkAuth(r) {
		writeS3Error(w, http.StatusForbidden, "AccessDenied", "Invalid S3 credentials or signature")
		return
	}

	path := strings.TrimPrefix(r.URL.Path, "/")
	q := r.URL.Query()

	// Root service endpoint: ListBuckets
	if path == "" {
		if r.Method == http.MethodGet {
			h.handleListBuckets(w)
			return
		}
		writeS3Error(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "Unsupported method on service root")
		return
	}

	parts := strings.SplitN(path, "/", 2)
	bucket := parts[0]
	key := ""
	if len(parts) == 2 {
		key = parts[1]
	}

	// Bucket-level operations
	if key == "" {
		switch r.Method {
		case http.MethodPut:
			h.handleCreateBucket(w, bucket)
		case http.MethodHead:
			h.handleHeadBucket(w, bucket)
		case http.MethodDelete:
			h.handleDeleteBucket(w, bucket)
		case http.MethodGet:
			h.handleListObjects(w, r, bucket)
		default:
			writeS3Error(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "Unsupported method on bucket")
		}
		return
	}

	// Multipart upload endpoints
	if r.Method == http.MethodPost && q.Has("uploads") {
		h.handleInitMultipart(w, r, bucket, key)
		return
	}
	if uploadID := q.Get("uploadId"); uploadID != "" {
		switch r.Method {
		case http.MethodPut:
			h.handleUploadPart(w, r, bucket, key, uploadID, q.Get("partNumber"))
		case http.MethodPost:
			h.handleCompleteMultipart(w, r, bucket, key, uploadID)
		case http.MethodDelete:
			h.handleAbortMultipart(w, uploadID)
		default:
			writeS3Error(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "Unsupported multipart method")
		}
		return
	}

	// Object-level operations
	switch r.Method {
	case http.MethodPut:
		if copySrc := r.Header.Get("X-Amz-Copy-Source"); copySrc != "" {
			h.handleCopyObject(w, copySrc, bucket, key)
			return
		}
		h.handlePutObject(w, r, bucket, key)
	case http.MethodGet:
		h.handleGetObject(w, r, bucket, key)
	case http.MethodHead:
		h.handleHeadObject(w, bucket, key)
	case http.MethodDelete:
		h.handleDeleteObject(w, bucket, key)
	default:
		writeS3Error(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "Unsupported method on object")
	}
}

func (h *Handler) checkAuth(r *http.Request) bool {
	cfg := h.engine.Config()
	if !cfg.RequireS3Auth {
		return true
	}
	// Accept direct access/secret headers for curl/simple clients.
	if r.Header.Get("X-PetaVault-Access-Key") == cfg.AccessKey && r.Header.Get("X-PetaVault-Secret-Key") == cfg.SecretKey {
		return true
	}
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 ") {
		return false
	}
	return verifySigV4Header(r, auth, cfg.AccessKey, cfg.SecretKey)
}

func verifySigV4Header(r *http.Request, auth, accessKey, secretKey string) bool {
	fields := make(map[string]string)
	for _, part := range strings.Split(strings.TrimPrefix(auth, "AWS4-HMAC-SHA256 "), ",") {
		kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
		if len(kv) == 2 {
			fields[kv[0]] = kv[1]
		}
	}
	credParts := strings.Split(fields["Credential"], "/")
	if len(credParts) < 5 || credParts[0] != accessKey {
		return false
	}
	dateStamp := credParts[1]
	region := credParts[2]
	service := credParts[3]
	signedHeaders := strings.Split(fields["SignedHeaders"], ";")
	providedSig := fields["Signature"]

	amzDate := r.Header.Get("X-Amz-Date")
	if amzDate == "" {
		return false
	}
	payloadHash := r.Header.Get("X-Amz-Content-Sha256")
	if payloadHash == "" {
		payloadHash = "UNSIGNED-PAYLOAD"
	}

	// Build canonical headers
	var canonHeaders strings.Builder
	for _, hdr := range signedHeaders {
		hdrLower := strings.ToLower(strings.TrimSpace(hdr))
		var val string
		if hdrLower == "host" {
			val = r.Host
		} else {
			val = strings.Join(r.Header.Values(hdrLower), ",")
		}
		canonHeaders.WriteString(hdrLower)
		canonHeaders.WriteByte(':')
		canonHeaders.WriteString(strings.TrimSpace(val))
		canonHeaders.WriteByte('\n')
	}

	// Build canonical query string
	qKeys := make([]string, 0, len(r.URL.Query()))
	for k := range r.URL.Query() {
		qKeys = append(qKeys, k)
	}
	sort.Strings(qKeys)
	var canonQuery strings.Builder
	for i, k := range qKeys {
		vals := r.URL.Query()[k]
		sort.Strings(vals)
		for j, v := range vals {
			if i > 0 || j > 0 {
				canonQuery.WriteByte('&')
			}
			canonQuery.WriteString(awsURIEncode(k))
			canonQuery.WriteByte('=')
			canonQuery.WriteString(awsURIEncode(v))
		}
	}

	canonicalRequest := strings.Join([]string{
		r.Method,
		r.URL.EscapedPath(),
		canonQuery.String(),
		canonHeaders.String(),
		fields["SignedHeaders"],
		payloadHash,
	}, "\n")

	crSum := sha256.Sum256([]byte(canonicalRequest))
	scope := fmt.Sprintf("%s/%s/%s/aws4_request", dateStamp, region, service)
	stringToSign := fmt.Sprintf("AWS4-HMAC-SHA256\n%s\n%s\n%s", amzDate, scope, hex.EncodeToString(crSum[:]))

	kDate := hmacSHA256([]byte("AWS4"+secretKey), dateStamp)
	kRegion := hmacSHA256(kDate, region)
	kService := hmacSHA256(kRegion, service)
	kSigning := hmacSHA256(kService, "aws4_request")
	expectedSig := hex.EncodeToString(hmacSHA256(kSigning, stringToSign))

	return hmac.Equal([]byte(expectedSig), []byte(providedSig))
}

func hmacSHA256(key []byte, msg string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(msg))
	return mac.Sum(nil)
}

func awsURIEncode(s string) string {
	esc := url.QueryEscape(s)
	return strings.ReplaceAll(esc, "+", "%20")
}

// --- XML Response Types ---

type listAllMyBucketsResult struct {
	XMLName xml.Name `xml:"ListAllMyBucketsResult"`
	Xmlns   string   `xml:"xmlns,attr"`
	Owner   struct {
		ID          string `xml:"ID"`
		DisplayName string `xml:"DisplayName"`
	} `xml:"Owner"`
	Buckets struct {
		Bucket []xmlBucket `xml:"Bucket"`
	} `xml:"Buckets"`
}

type xmlBucket struct {
	Name         string `xml:"Name"`
	CreationDate string `xml:"CreationDate"`
}

type listBucketResult struct {
	XMLName        xml.Name          `xml:"ListBucketResult"`
	Xmlns          string            `xml:"xmlns,attr"`
	Name           string            `xml:"Name"`
	Prefix         string            `xml:"Prefix"`
	Delimiter      string            `xml:"Delimiter,omitempty"`
	KeyCount       int               `xml:"KeyCount"`
	MaxKeys        int               `xml:"MaxKeys"`
	IsTruncated    bool              `xml:"IsTruncated"`
	Contents       []xmlObject       `xml:"Contents"`
	CommonPrefixes []xmlCommonPrefix `xml:"CommonPrefixes"`
}

type xmlObject struct {
	Key          string `xml:"Key"`
	LastModified string `xml:"LastModified"`
	ETag         string `xml:"ETag"`
	Size         uint64 `xml:"Size"`
	StorageClass string `xml:"StorageClass"`
}

type xmlCommonPrefix struct {
	Prefix string `xml:"Prefix"`
}

type copyObjectResult struct {
	XMLName      xml.Name `xml:"CopyObjectResult"`
	Xmlns        string   `xml:"xmlns,attr"`
	LastModified string   `xml:"LastModified"`
	ETag         string   `xml:"ETag"`
}

type initMultipartResult struct {
	XMLName  xml.Name `xml:"InitiateMultipartUploadResult"`
	Xmlns    string   `xml:"xmlns,attr"`
	Bucket   string   `xml:"Bucket"`
	Key      string   `xml:"Key"`
	UploadId string   `xml:"UploadId"`
}

type completeMultipartResult struct {
	XMLName  xml.Name `xml:"CompleteMultipartUploadResult"`
	Xmlns    string   `xml:"xmlns,attr"`
	Location string   `xml:"Location"`
	Bucket   string   `xml:"Bucket"`
	Key      string   `xml:"Key"`
	ETag     string   `xml:"ETag"`
}

type s3ErrorXML struct {
	XMLName xml.Name `xml:"Error"`
	Code    string   `xml:"Code"`
	Message string   `xml:"Message"`
}

func writeXML(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(xml.Header))
	_ = xml.NewEncoder(w).Encode(v)
}

func writeS3Error(w http.ResponseWriter, status int, code, msg string) {
	writeXML(w, status, s3ErrorXML{Code: code, Message: msg})
}

// --- Handlers ---

func (h *Handler) handleListBuckets(w http.ResponseWriter) {
	bkts := h.engine.ListBuckets()
	res := listAllMyBucketsResult{Xmlns: s3XMLNS}
	res.Owner.ID = "petavault"
	res.Owner.DisplayName = "PetaVault"
	for _, b := range bkts {
		res.Buckets.Bucket = append(res.Buckets.Bucket, xmlBucket{
			Name:         b.Name,
			CreationDate: b.CreatedAt.UTC().Format(time.RFC3339),
		})
	}
	writeXML(w, http.StatusOK, res)
}

func (h *Handler) handleCreateBucket(w http.ResponseWriter, bucket string) {
	_, err := h.engine.CreateBucket(bucket)
	if err != nil {
		switch {
		case errors.Is(err, storage.ErrBucketExists):
			writeS3Error(w, http.StatusConflict, "BucketAlreadyOwnedByYou", err.Error())
		case errors.Is(err, storage.ErrInvalidBucket):
			writeS3Error(w, http.StatusBadRequest, "InvalidBucketName", err.Error())
		default:
			writeS3Error(w, http.StatusInternalServerError, "InternalError", err.Error())
		}
		return
	}
	w.Header().Set("Location", "/"+bucket)
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) handleHeadBucket(w http.ResponseWriter, bucket string) {
	if !h.engine.BucketExists(bucket) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) handleDeleteBucket(w http.ResponseWriter, bucket string) {
	err := h.engine.DeleteBucket(bucket, false)
	if err != nil {
		switch {
		case errors.Is(err, storage.ErrBucketNotFound):
			writeS3Error(w, http.StatusNotFound, "NoSuchBucket", err.Error())
		case errors.Is(err, storage.ErrBucketNotEmpty):
			writeS3Error(w, http.StatusConflict, "BucketNotEmpty", err.Error())
		default:
			writeS3Error(w, http.StatusInternalServerError, "InternalError", err.Error())
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) handleListObjects(w http.ResponseWriter, r *http.Request, bucket string) {
	q := r.URL.Query()
	prefix := q.Get("prefix")
	delimiter := q.Get("delimiter")
	maxKeys := 1000
	if mk := q.Get("max-keys"); mk != "" {
		if v, err := strconv.Atoi(mk); err == nil && v > 0 {
			maxKeys = v
		}
	}

	objs, prefixes, err := h.engine.ListObjects(bucket, prefix, delimiter, maxKeys)
	if err != nil {
		if errors.Is(err, storage.ErrBucketNotFound) {
			writeS3Error(w, http.StatusNotFound, "NoSuchBucket", err.Error())
			return
		}
		writeS3Error(w, http.StatusInternalServerError, "InternalError", err.Error())
		return
	}

	res := listBucketResult{
		Xmlns:     s3XMLNS,
		Name:      bucket,
		Prefix:    prefix,
		Delimiter: delimiter,
		KeyCount:  len(objs) + len(prefixes),
		MaxKeys:   maxKeys,
	}
	for _, o := range objs {
		res.Contents = append(res.Contents, xmlObject{
			Key:          o.Key,
			LastModified: o.UpdatedAt.UTC().Format(time.RFC3339),
			ETag:         fmt.Sprintf("%q", o.ETag),
			Size:         o.Size,
			StorageClass: "STANDARD",
		})
	}
	for _, p := range prefixes {
		res.CommonPrefixes = append(res.CommonPrefixes, xmlCommonPrefix{Prefix: p})
	}
	writeXML(w, http.StatusOK, res)
}

func (h *Handler) handlePutObject(w http.ResponseWriter, r *http.Request, bucket, key string) {
	meta := make(map[string]string)
	for k, vals := range r.Header {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "x-amz-meta-") && len(vals) > 0 {
			meta[strings.TrimPrefix(lk, "x-amz-meta-")] = vals[0]
		}
	}
	obj, err := h.engine.PutObject(bucket, key, r.Header.Get("Content-Type"), r.Body, meta)
	if err != nil {
		if errors.Is(err, storage.ErrBucketNotFound) {
			writeS3Error(w, http.StatusNotFound, "NoSuchBucket", err.Error())
			return
		}
		writeS3Error(w, http.StatusInternalServerError, "InternalError", err.Error())
		return
	}
	w.Header().Set("ETag", fmt.Sprintf("%q", obj.ETag))
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) handleCopyObject(w http.ResponseWriter, copySrc, dstBucket, dstKey string) {
	decoded, err := url.PathUnescape(strings.TrimPrefix(copySrc, "/"))
	if err != nil {
		decoded = strings.TrimPrefix(copySrc, "/")
	}
	parts := strings.SplitN(decoded, "/", 2)
	if len(parts) != 2 {
		writeS3Error(w, http.StatusBadRequest, "InvalidArgument", "Invalid x-amz-copy-source")
		return
	}
	obj, err := h.engine.CopyObject(parts[0], parts[1], dstBucket, dstKey)
	if err != nil {
		if errors.Is(err, storage.ErrBucketNotFound) || errors.Is(err, storage.ErrObjectNotFound) {
			writeS3Error(w, http.StatusNotFound, "NoSuchKey", err.Error())
			return
		}
		writeS3Error(w, http.StatusInternalServerError, "InternalError", err.Error())
		return
	}
	writeXML(w, http.StatusOK, copyObjectResult{
		Xmlns:        s3XMLNS,
		LastModified: obj.UpdatedAt.UTC().Format(time.RFC3339),
		ETag:         fmt.Sprintf("%q", obj.ETag),
	})
}

func (h *Handler) handleHeadObject(w http.ResponseWriter, bucket, key string) {
	obj, err := h.engine.HeadObject(bucket, key)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	setObjectHeaders(w, obj)
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) handleGetObject(w http.ResponseWriter, r *http.Request, bucket, key string) {
	obj, err := h.engine.HeadObject(bucket, key)
	if err != nil {
		if errors.Is(err, storage.ErrBucketNotFound) {
			writeS3Error(w, http.StatusNotFound, "NoSuchBucket", err.Error())
			return
		}
		writeS3Error(w, http.StatusNotFound, "NoSuchKey", err.Error())
		return
	}

	rangeHdr := r.Header.Get("Range")
	if rangeHdr != "" && obj.Size > 0 {
		start, end, ok := parseByteRange(rangeHdr, int64(obj.Size))
		if !ok {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", obj.Size))
			writeS3Error(w, http.StatusRequestedRangeNotSatisfiable, "InvalidRange", "Invalid byte range")
			return
		}
		var buf bytes.Buffer
		if _, n, err := h.engine.GetObjectRange(bucket, key, start, end, &buf); err != nil {
			writeS3Error(w, http.StatusInternalServerError, "InternalError", err.Error())
			return
		} else {
			setObjectHeaders(w, obj)
			w.Header().Set("Content-Length", strconv.FormatInt(n, 10))
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, obj.Size))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(buf.Bytes())
			return
		}
	}

	setObjectHeaders(w, obj)
	w.WriteHeader(http.StatusOK)
	_, _ = h.engine.GetObject(bucket, key, w)
}

func (h *Handler) handleDeleteObject(w http.ResponseWriter, bucket, key string) {
	err := h.engine.DeleteObject(bucket, key)
	if err != nil && !errors.Is(err, storage.ErrObjectNotFound) {
		if errors.Is(err, storage.ErrBucketNotFound) {
			writeS3Error(w, http.StatusNotFound, "NoSuchBucket", err.Error())
			return
		}
		writeS3Error(w, http.StatusInternalServerError, "InternalError", err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- Multipart Uploads ---

func (h *Handler) handleInitMultipart(w http.ResponseWriter, r *http.Request, bucket, key string) {
	if !h.engine.BucketExists(bucket) {
		writeS3Error(w, http.StatusNotFound, "NoSuchBucket", "Bucket not found")
		return
	}
	id, err := storage.RandomHex(16)
	if err != nil {
		writeS3Error(w, http.StatusInternalServerError, "InternalError", err.Error())
		return
	}
	tmpDir, err := os.MkdirTemp("", "petavault-mp-*")
	if err != nil {
		writeS3Error(w, http.StatusInternalServerError, "InternalError", err.Error())
		return
	}
	h.mpMu.Lock()
	h.uploads[id] = &multipartUpload{
		ID:          id,
		Bucket:      bucket,
		Key:         key,
		ContentType: r.Header.Get("Content-Type"),
		Dir:         tmpDir,
		Parts:       make(map[int]string),
		CreatedAt:   time.Now().UTC(),
	}
	h.mpMu.Unlock()

	writeXML(w, http.StatusOK, initMultipartResult{
		Xmlns:    s3XMLNS,
		Bucket:   bucket,
		Key:      key,
		UploadId: id,
	})
}

func (h *Handler) handleUploadPart(w http.ResponseWriter, r *http.Request, _, _, uploadID, partNumStr string) {
	partNum, err := strconv.Atoi(partNumStr)
	if err != nil || partNum < 1 {
		writeS3Error(w, http.StatusBadRequest, "InvalidArgument", "Invalid partNumber")
		return
	}
	h.mpMu.Lock()
	up, ok := h.uploads[uploadID]
	h.mpMu.Unlock()
	if !ok {
		writeS3Error(w, http.StatusNotFound, "NoSuchUpload", "Multipart upload not found")
		return
	}
	partPath := filepath.Join(up.Dir, fmt.Sprintf("part-%06d", partNum))
	f, err := os.Create(partPath)
	if err != nil {
		writeS3Error(w, http.StatusInternalServerError, "InternalError", err.Error())
		return
	}
	sum := md5.New()
	_, copyErr := io.Copy(io.MultiWriter(f, sum), r.Body)
	_ = f.Close()
	if copyErr != nil {
		writeS3Error(w, http.StatusInternalServerError, "InternalError", copyErr.Error())
		return
	}

	h.mpMu.Lock()
	up.Parts[partNum] = partPath
	h.mpMu.Unlock()

	w.Header().Set("ETag", fmt.Sprintf("%q", hex.EncodeToString(sum.Sum(nil))))
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) handleCompleteMultipart(w http.ResponseWriter, r *http.Request, bucket, key, uploadID string) {
	h.mpMu.Lock()
	up, ok := h.uploads[uploadID]
	if ok {
		delete(h.uploads, uploadID)
	}
	h.mpMu.Unlock()
	if !ok {
		writeS3Error(w, http.StatusNotFound, "NoSuchUpload", "Multipart upload not found")
		return
	}
	defer os.RemoveAll(up.Dir)

	partNums := make([]int, 0, len(up.Parts))
	for pn := range up.Parts {
		partNums = append(partNums, pn)
	}
	sort.Ints(partNums)

	readers := make([]io.Reader, 0, len(partNums))
	files := make([]*os.File, 0, len(partNums))
	for _, pn := range partNums {
		f, err := os.Open(up.Parts[pn])
		if err != nil {
			for _, of := range files {
				_ = of.Close()
			}
			writeS3Error(w, http.StatusInternalServerError, "InternalError", err.Error())
			return
		}
		files = append(files, f)
		readers = append(readers, f)
	}
	defer func() {
		for _, f := range files {
			_ = f.Close()
		}
	}()

	obj, err := h.engine.PutObject(bucket, key, up.ContentType, io.MultiReader(readers...), nil)
	if err != nil {
		writeS3Error(w, http.StatusInternalServerError, "InternalError", err.Error())
		return
	}
	writeXML(w, http.StatusOK, completeMultipartResult{
		Xmlns:    s3XMLNS,
		Location: fmt.Sprintf("http://%s/%s/%s", r.Host, bucket, key),
		Bucket:   bucket,
		Key:      key,
		ETag:     fmt.Sprintf("%q", obj.ETag),
	})
}

func (h *Handler) handleAbortMultipart(w http.ResponseWriter, uploadID string) {
	h.mpMu.Lock()
	up, ok := h.uploads[uploadID]
	if ok {
		delete(h.uploads, uploadID)
	}
	h.mpMu.Unlock()
	if ok {
		_ = os.RemoveAll(up.Dir)
	}
	w.WriteHeader(http.StatusNoContent)
}

func setObjectHeaders(w http.ResponseWriter, obj *storage.ObjectMeta) {
	w.Header().Set("Content-Type", obj.ContentType)
	w.Header().Set("Content-Length", strconv.FormatUint(obj.Size, 10))
	w.Header().Set("ETag", fmt.Sprintf("%q", obj.ETag))
	w.Header().Set("Last-Modified", obj.UpdatedAt.UTC().Format(http.TimeFormat))
	w.Header().Set("Accept-Ranges", "bytes")
	for k, v := range obj.Metadata {
		w.Header().Set("X-Amz-Meta-"+k, v)
	}
}

func parseByteRange(hdr string, size int64) (int64, int64, bool) {
	if !strings.HasPrefix(hdr, "bytes=") {
		return 0, 0, false
	}
	spec := strings.TrimSpace(strings.TrimPrefix(hdr, "bytes="))
	if strings.Contains(spec, ",") {
		spec = strings.SplitN(spec, ",", 2)[0]
	}
	parts := strings.SplitN(spec, "-", 2)
	if len(parts) != 2 {
		return 0, 0, false
	}
	if parts[0] == "" {
		suffix, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil || suffix <= 0 {
			return 0, 0, false
		}
		if suffix > size {
			suffix = size
		}
		return size - suffix, size - 1, true
	}
	start, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || start < 0 || start >= size {
		return 0, 0, false
	}
	end := size - 1
	if parts[1] != "" {
		e, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil || e < start {
			return 0, 0, false
		}
		if e < end {
			end = e
		}
	}
	return start, end, true
}
