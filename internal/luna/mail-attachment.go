package luna

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/quotedprintable"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/tidwall/gjson"
)

// Attachments of one message, listed by GET /api/mail/message and downloaded by
// GET /api/mail/attachment. The id is the MIME part: Gmail's partId, or the IMAP
// section path ("2", "1.2"), both stable for the life of the message. Downloads
// use the Gmail API's GET calls and IMAP EXAMINE with BODY.PEEK, so nothing is
// marked read.

const (
	mailAttachmentCap     = 25 << 20
	mailAttachmentTimeout = 60 * time.Second
)

var errMailAttachmentTooLarge = errors.New("attachment over the size cap")

type mailAttachment struct {
	ID       string `json:"id"`
	Filename string `json:"filename"`
	MimeType string `json:"mime_type"`
	// Bytes after decoding; for IMAP an estimate from the encoded size
	Size int64 `json:"size"`
}

// GET ?account=&id=&attachment= gives the attachment's bytes
func newMailAttachmentHandler(token string, list mailSourceList) http.Handler {
	return mailAuth(token, func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		account, id, attachmentID := query.Get("account"), query.Get("id"), query.Get("attachment")
		if account == "" || id == "" || attachmentID == "" {
			http.Error(w, "account, id and attachment are required", http.StatusBadRequest)
			return
		}
		sources, _, err := list()
		index := slices.IndexFunc(sources, func(s mailSource) bool { return strings.EqualFold(s.account, account) })
		if index < 0 {
			if err != nil {
				slog.Error("Connected mail accounts could not be read", "error", err)
				http.Error(w, "connected accounts unreadable", http.StatusBadGateway)
				return
			}
			http.Error(w, "no such mailbox", http.StatusNotFound)
			return
		}
		source := sources[index]
		ctx, cancel := context.WithTimeout(r.Context(), mailAttachmentTimeout)
		defer cancel()
		attachment, data, err := source.searcher.attachment(ctx, id, attachmentID)
		switch {
		case errors.Is(err, errMailNotFound):
			http.Error(w, "no such attachment", http.StatusNotFound)
			return
		case errors.Is(err, errMailAttachmentTooLarge) || len(data) > mailAttachmentCap:
			http.Error(w, fmt.Sprintf("attachment is over %d MB", mailAttachmentCap>>20), http.StatusRequestEntityTooLarge)
			return
		case err != nil:
			slog.Error("Mail attachment read failed", "account", source.account, "error", err)
			http.Error(w, "attachment read failed", http.StatusBadGateway)
			return
		}
		contentType := "application/octet-stream"
		if mediaType, params, err := mime.ParseMediaType(attachment.MimeType); err == nil && strings.Contains(mediaType, "/") {
			delete(params, "name")
			contentType = mime.FormatMediaType(mediaType, params)
		}
		w.Header().Set("Content-Type", contentType)
		disposition := mime.FormatMediaType("attachment", map[string]string{"filename": attachment.Filename})
		if disposition == "" || attachment.Filename == "" {
			disposition = "attachment"
		}
		w.Header().Set("Content-Disposition", disposition)
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")
		w.Write(data)
	})
}

// Every part of a Gmail payload with a filename
func gmailAttachments(payload gjson.Result) []mailAttachment {
	var out []mailAttachment
	var walk func(part gjson.Result)
	walk = func(part gjson.Result) {
		if name := part.Get("filename").String(); name != "" {
			out = append(out, mailAttachment{
				ID: part.Get("partId").String(), Filename: name,
				MimeType: part.Get("mimeType").String(), Size: part.Get("body.size").Int(),
			})
		}
		for _, child := range part.Get("parts").Array() {
			walk(child)
		}
	}
	walk(payload)
	return out
}

func (s *gmailSearcher) attachment(ctx context.Context, id, attachmentID string) (mailAttachment, []byte, error) {
	token, err := s.token(ctx)
	if err != nil {
		return mailAttachment{}, nil, err
	}
	get := s.getter(ctx, token)
	// Read fresh: the part's attachmentId comes from this read, not the cache
	data, err := get("/messages/"+url.PathEscape(id), url.Values{"format": {"full"}})
	var failure *gmailError
	if errors.As(err, &failure) && (failure.status == http.StatusNotFound || failure.status == http.StatusBadRequest) {
		return mailAttachment{}, nil, errMailNotFound
	}
	if err != nil {
		return mailAttachment{}, nil, fmt.Errorf("reading message: %w", err)
	}
	var part gjson.Result
	var walk func(p gjson.Result)
	walk = func(p gjson.Result) {
		if p.Get("partId").String() == attachmentID && p.Get("filename").String() != "" {
			part = p
		}
		for _, child := range p.Get("parts").Array() {
			walk(child)
		}
	}
	walk(data.Get("payload"))
	if !part.Exists() {
		return mailAttachment{}, nil, errMailNotFound
	}
	attachment := mailAttachment{ID: attachmentID, Filename: part.Get("filename").String(),
		MimeType: part.Get("mimeType").String(), Size: part.Get("body.size").Int()}
	if attachment.Size > mailAttachmentCap {
		return mailAttachment{}, nil, errMailAttachmentTooLarge
	}
	encoded := part.Get("body.data").String()
	if encoded == "" {
		remote := part.Get("body.attachmentId").String()
		if remote == "" {
			return mailAttachment{}, nil, errMailNotFound
		}
		body, err := get("/messages/"+url.PathEscape(id)+"/attachments/"+url.PathEscape(remote), url.Values{})
		if err != nil {
			return mailAttachment{}, nil, fmt.Errorf("reading attachment: %w", err)
		}
		encoded = body.Get("data").String()
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(encoded, "="))
	if err != nil {
		return mailAttachment{}, nil, fmt.Errorf("decoding attachment: %w", err)
	}
	return attachment, raw, nil
}

// Every single part of an IMAP body structure that has a filename or is marked as an
// attachment; parts inside an attached message are left to that message
func imapAttachments(structure imap.BodyStructure) []mailAttachment {
	var out []mailAttachment
	if structure == nil {
		return out
	}
	structure.Walk(func(path []int, part imap.BodyStructure) bool {
		single, ok := part.(*imap.BodyStructureSinglePart)
		if !ok {
			return true
		}
		name := single.Filename()
		if decoded, err := new(mime.WordDecoder).DecodeHeader(name); err == nil {
			name = decoded
		}
		disposition := single.Disposition()
		if name == "" && (disposition == nil || !strings.EqualFold(disposition.Value, "attachment")) {
			return true
		}
		ids := make([]string, len(path))
		for i, n := range path {
			ids[i] = strconv.Itoa(n)
		}
		size := int64(single.Size)
		if strings.EqualFold(single.Encoding, "base64") {
			// 76 characters and CRLF per line carry 57 bytes
			size = size * 57 / 78
		}
		out = append(out, mailAttachment{ID: strings.Join(ids, "."), Filename: name, MimeType: single.MediaType(), Size: size})
		return true
	})
	return out
}

// The part path of an IMAP attachment id such as "1.2"
func parseIMAPPartPath(id string) ([]int, bool) {
	var path []int
	for field := range strings.SplitSeq(id, ".") {
		n, err := strconv.Atoi(field)
		if err != nil || n < 1 || strconv.Itoa(n) != field {
			return nil, false
		}
		path = append(path, n)
	}
	return path, len(path) > 0
}

func (s *imapMailSearcher) attachment(ctx context.Context, id, attachmentID string) (mailAttachment, []byte, error) {
	folder, uid, ok := parseIMAPMailID(id)
	path, pathOK := parseIMAPPartPath(attachmentID)
	if !ok || !pathOK {
		return mailAttachment{}, nil, errMailNotFound
	}
	defer s.lock()()
	client, done, err := s.login(ctx)
	if err != nil {
		return mailAttachment{}, nil, err
	}
	defer done()
	defer func() { client.Logout().Wait() }()

	if _, err := client.Select(folder, &imap.SelectOptions{ReadOnly: true}).Wait(); err != nil {
		var refused *imap.Error
		if errors.As(err, &refused) && refused.Type == imap.StatusResponseTypeNo &&
			(refused.Code == "" || refused.Code == imap.ResponseCodeNonExistent) {
			return mailAttachment{}, nil, errMailNotFound
		}
		return mailAttachment{}, nil, fmt.Errorf("examining %s: %w", folder, err)
	}
	uids := imap.UIDSetNum(imap.UID(uid))
	structures, err := client.Fetch(uids, &imap.FetchOptions{UID: true, BodyStructure: &imap.FetchItemBodyStructure{Extended: true}}).Collect()
	if err != nil {
		return mailAttachment{}, nil, fmt.Errorf("fetching structure from %s: %w", folder, err)
	}
	if len(structures) == 0 {
		return mailAttachment{}, nil, errMailNotFound
	}
	listed := imapAttachments(structures[0].BodyStructure)
	index := slices.IndexFunc(listed, func(a mailAttachment) bool { return a.ID == attachmentID })
	if index < 0 {
		return mailAttachment{}, nil, errMailNotFound
	}
	attachment := listed[index]
	if attachment.Size > mailAttachmentCap {
		return mailAttachment{}, nil, errMailAttachmentTooLarge
	}
	var encoding string
	structures[0].BodyStructure.Walk(func(p []int, part imap.BodyStructure) bool {
		if single, ok := part.(*imap.BodyStructureSinglePart); ok && slices.Equal(p, path) {
			encoding = single.Encoding
		}
		return true
	})
	// Base64 needs four characters for three bytes, plus line breaks
	section := &imap.FetchItemBodySection{Part: path, Peek: true, Partial: &imap.SectionPartial{Size: mailAttachmentCap * 3 / 2}}
	bodies, err := client.Fetch(uids, &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{section}}).Collect()
	if err != nil {
		return mailAttachment{}, nil, fmt.Errorf("fetching attachment from %s: %w", folder, err)
	}
	if len(bodies) == 0 {
		return mailAttachment{}, nil, errMailNotFound
	}
	data, err := decodeMailPart(bodies[0].FindBodySection(section), encoding)
	if err != nil {
		return mailAttachment{}, nil, fmt.Errorf("decoding attachment: %w", err)
	}
	if len(data) > mailAttachmentCap {
		return mailAttachment{}, nil, errMailAttachmentTooLarge
	}
	return attachment, data, nil
}

// Undoes a part's Content-Transfer-Encoding
func decodeMailPart(raw []byte, encoding string) ([]byte, error) {
	switch strings.ToLower(encoding) {
	case "base64":
		clean := bytes.Map(func(r rune) rune {
			if r == '\r' || r == '\n' || r == ' ' || r == '\t' {
				return -1
			}
			return r
		}, raw)
		return base64.RawStdEncoding.DecodeString(strings.TrimRight(string(clean), "="))
	case "quoted-printable":
		return io.ReadAll(quotedprintable.NewReader(bytes.NewReader(raw)))
	default:
		return raw, nil
	}
}
