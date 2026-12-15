package bridge

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/coder/acp-go-sdk"

	"github.com/jamestelfer/acp-bridge/internal/crush"
)

// promptCapabilities is the content the bridge forwards beyond text and
// resource links, which every agent accepts. Crush's POST /agent takes
// attachments: it inlines text/* content into the prompt, passes audio/* to a
// model with audio, and passes images and PDFs to a model with vision.
var promptCapabilities = acp.PromptCapabilities{Image: true, Audio: true, EmbeddedContext: true}

// errContent marks prompt content the bridge cannot send to Crush.
var errContent = errors.New("unsupported prompt content")

// refuseContent logs prompt content the bridge will not send and returns the
// error that tells the editor why.
func (a *Agent) refuseContent(ctx context.Context, id acp.SessionId, err error) error {
	a.log.WarnContext(ctx, "prompt content refused", "session_id", string(id), "error", err.Error())
	return acp.NewInvalidParams(map[string]string{"error": err.Error()})
}

// crushPrompt maps ACP content blocks onto a Crush prompt. Text and resource
// links become the prompt text; images, audio, and embedded resources become
// attachments. It fails on content Crush would drop, rather than drop it.
func crushPrompt(blocks []acp.ContentBlock) (crush.Prompt, error) {
	var text strings.Builder
	var p crush.Prompt
	for _, b := range blocks {
		switch {
		case b.Text != nil:
			text.WriteString(b.Text.Text)
		case b.ResourceLink != nil:
			// Crush reads the file with its own tools.
			fmt.Fprintf(&text, "[@%s](%s)", b.ResourceLink.Name, b.ResourceLink.Uri)
		case b.Image != nil:
			a, err := imageAttachment(b.Image)
			if err != nil {
				return crush.Prompt{}, err
			}
			p.Attachments = append(p.Attachments, a)
		case b.Resource != nil:
			a, err := resourceAttachment(b.Resource.Resource)
			if err != nil {
				return crush.Prompt{}, err
			}
			p.Attachments = append(p.Attachments, a)
		case b.Audio != nil:
			a, err := audioAttachment(b.Audio)
			if err != nil {
				return crush.Prompt{}, err
			}
			p.Attachments = append(p.Attachments, a)
		default:
			return crush.Prompt{}, fmt.Errorf("%w: unknown content block", errContent)
		}
	}
	p.Text = text.String()
	// Crush refuses a prompt with neither text nor a text attachment.
	if strings.TrimSpace(p.Text) == "" && !hasContent(p, isText) {
		if len(p.Attachments) > 0 {
			return crush.Prompt{}, fmt.Errorf("%w: a prompt needs text; Crush requires a text message to be included with an attachment (image, audio, or PDF)", errContent)
		}
		return crush.Prompt{}, fmt.Errorf("%w: a prompt needs text; Crush refuses an empty prompt", errContent)
	}
	return p, nil
}

func imageAttachment(img *acp.ContentBlockImage) (crush.Attachment, error) {
	if !isImage(img.MimeType) {
		return crush.Attachment{}, fmt.Errorf("%w: image block of type %q", errContent, img.MimeType)
	}
	data, err := base64.StdEncoding.DecodeString(img.Data)
	if err != nil {
		return crush.Attachment{}, fmt.Errorf("%w: image data is not base64: %w", errContent, err)
	}
	a := crush.Attachment{FileName: "image", MimeType: img.MimeType, Content: data}
	if img.Uri != nil {
		a.FilePath, a.FileName = uriFile(*img.Uri)
	}
	return a, nil
}

func audioAttachment(aud *acp.ContentBlockAudio) (crush.Attachment, error) {
	mime := audioType(aud.MimeType)
	if !isAudio(mime) {
		return crush.Attachment{}, fmt.Errorf("%w: audio block of type %q", errContent, aud.MimeType)
	}
	data, err := base64.StdEncoding.DecodeString(aud.Data)
	if err != nil {
		return crush.Attachment{}, fmt.Errorf("%w: audio data is not base64: %w", errContent, err)
	}
	return crush.Attachment{FileName: "audio", MimeType: mime, Content: data}, nil
}

func resourceAttachment(r acp.EmbeddedResourceResource) (crush.Attachment, error) {
	switch {
	case r.TextResourceContents != nil:
		res := r.TextResourceContents
		a := crush.Attachment{MimeType: "text/plain", Content: []byte(res.Text)}
		// Crush inlines only text/* content; any other type would reach the
		// model as a binary file.
		if res.MimeType != nil && isText(*res.MimeType) {
			a.MimeType = *res.MimeType
		}
		a.FilePath, a.FileName = uriFile(res.Uri)
		return a, nil
	case r.BlobResourceContents != nil:
		res := r.BlobResourceContents
		data, err := base64.StdEncoding.DecodeString(res.Blob)
		if err != nil {
			return crush.Attachment{}, fmt.Errorf("%w: resource %s is not base64: %w", errContent, res.Uri, err)
		}
		mime := ""
		if res.MimeType != nil {
			mime = *res.MimeType
		}
		mime = blobType(mime, data)
		a := crush.Attachment{MimeType: mime, Content: data}
		a.FilePath, a.FileName = uriFile(res.Uri)
		switch {
		case isText(mime), isImage(mime), isAudio(mime):
		case isPDF(mime):
			// Crush stores the prompt before a provider reads it, and sends it
			// again with every later turn. A file no provider accepts would
			// fail them all.
			if !hasPDFHeader(data) {
				return crush.Attachment{}, fmt.Errorf("%w: resource %s is declared as a PDF but its content is not a PDF", errContent, res.Uri)
			}
			if a.FileName == "." || a.FileName == "/" || a.FileName == string(filepath.Separator) { // the URI names no file
				a.FileName = "document.pdf"
			}
		default:
			return crush.Attachment{}, fmt.Errorf("%w: binary resource %s of type %q", errContent, res.Uri, mime)
		}
		return a, nil
	}
	return crush.Attachment{}, fmt.Errorf("%w: empty resource", errContent)
}

const pdfType = "application/pdf"

func isText(mime string) bool  { return strings.HasPrefix(mime, "text/") }
func isImage(mime string) bool { return strings.HasPrefix(mime, "image/") }
func isAudio(mime string) bool {
	subtype, ok := strings.CutPrefix(mime, "audio/")
	return ok && subtype != "" && !strings.ContainsAny(subtype, "/ \t")
}
func isPDF(mime string) bool { return mime == pdfType }

func audioType(declared string) string {
	essence, _, _ := strings.Cut(declared, ";")
	return strings.ToLower(strings.TrimSpace(essence))
}

// blobType is the type to send a binary resource to Crush as: the declared one,
// except that PDFs and audio types are normalised to lowercase without
// parameters. Crush's providers match application/pdf and OpenAI audio types
// exactly, and drop a file whose type has parameters or another case. Content
// with no type, or the generic one, is a PDF when it starts as one; a .pdf name
// alone does not make it one.
func blobType(declared string, data []byte) string {
	essence, _, _ := strings.Cut(declared, ";")
	switch norm := strings.ToLower(strings.TrimSpace(essence)); {
	case norm == pdfType:
		return pdfType
	case norm == "", norm == "application/octet-stream":
		if http.DetectContentType(data) == pdfType {
			return pdfType
		}
	case isAudio(norm):
		return norm
	}
	return declared
}

// hasPDFHeader reports whether data has a PDF header within its first 1024
// bytes, where PDF readers look for one.
func hasPDFHeader(data []byte) bool {
	return bytes.Contains(data[:min(len(data), 1024)], []byte("%PDF-"))
}

// contentGate is a kind of content Crush sends only to a model that accepts it,
// and otherwise drops without telling the model.
type contentGate struct {
	plural  string // what the user is told the model does not accept
	needs   string // what a model that accepts it has
	is      func(mime string) bool
	accepts func(crush.Model) bool
	// confirm refuses the content unless Crush says what the session's model
	// accepts. Without it, the content is sent to a model Crush does not list,
	// and Crush decides.
	confirm bool
}

var contentGates = []contentGate{
	{plural: "images", needs: "vision", is: isImage, accepts: func(m crush.Model) bool { return m.Vision }},
	{plural: "audio attachments", needs: "audio", is: isAudio, accepts: func(m crush.Model) bool { return m.Audio }},
	// Crush has no capability for PDFs and goes by vision.
	{plural: "PDFs", needs: "vision", is: isPDF, accepts: func(m crush.Model) bool { return m.Vision }, confirm: true},
}

// hasContent reports whether p carries an attachment of a type is accepts.
func hasContent(p crush.Prompt, is func(mime string) bool) bool {
	return slices.ContainsFunc(p.Attachments, func(a crush.Attachment) bool { return is(a.MimeType) })
}

// gatedIn returns the gates of the content p carries.
func gatedIn(p crush.Prompt) []contentGate {
	var gated []contentGate
	for _, g := range contentGates {
		if hasContent(p, g.is) {
			gated = append(gated, g)
		}
	}
	return gated
}

// checkCompactContent fails when p, a /compact command, carries gated content:
// a compaction sends Crush no attachments. Attached text is let through, and
// ignored: an editor may add context to a prompt on its own.
func checkCompactContent(p crush.Prompt) error {
	if gated := gatedIn(p); len(gated) > 0 {
		return fmt.Errorf("%w: /compact does not take %s; send them with a prompt of their own", errContent, gated[0].plural)
	}
	return nil
}

// uriFile names the file at uri: its local path for a file URI, else the URI
// itself, and the last element of its path. Crush only shows the path to the
// model, so a URI it cannot open still tells the model where content came from.
func uriFile(uri string) (filePath, name string) {
	if p, ok := localPath(uri); ok {
		return p, filepath.Base(p)
	}
	name = path.Base(uri)
	if u, err := url.Parse(uri); err == nil && u.Path != "" {
		name = path.Base(u.Path)
	}
	return uri, name
}

// localPath returns the path a file URI names.
func localPath(uri string) (string, bool) {
	u, err := url.Parse(uri)
	if err != nil || u.Scheme != "file" || u.Path == "" {
		return "", false
	}
	p := u.Path
	if runtime.GOOS == "windows" && len(p) >= 3 && p[0] == '/' && p[2] == ':' {
		p = p[1:] // file:///C:/x names C:/x
	}
	return filepath.FromSlash(p), true
}

// checkCapabilities fails when p carries gated content that the session's model
// does not accept, as far as Crush says. See contentGate.confirm for what
// happens when it does not say.
func (a *Agent) checkCapabilities(ctx context.Context, backend Backend, sid string, p crush.Prompt) error {
	gated := gatedIn(p)
	if len(gated) == 0 {
		return nil
	}
	models, err := backend.Models(ctx)
	var running crush.ActiveModel
	if err == nil {
		running, err = backend.SessionModel(ctx, sid)
	}
	if err != nil {
		a.log.WarnContext(ctx, "model capabilities not read", "session_id", sid, "error", err)
	}
	// Crush names no model for a session it could not build one for. The
	// directory's default then stands in for images and audio, and confirms nothing.
	known := running.Selected.Model != ""
	if known {
		models.Current = running.Selected
	} else if _, unusable := unusableProvider(models); err == nil && unusable {
		return nil // Crush refuses the whole prompt, and the bridge explains that
	}
	m, listed := models.CurrentModel()
	if !listed {
		m = running.Model
	}
	for _, g := range gated {
		switch {
		case g.confirm && !known:
			return fmt.Errorf("%w: Crush did not report whether the current model accepts %s; send the prompt again, or without them",
				errContent, g.plural)
		case !g.confirm && !listed, g.accepts(m):
			continue
		}
		return fmt.Errorf("%w: the current model, %s, does not accept %s; switch to a model with %s, or send the prompt without them",
			errContent, cmp.Or(m.Name, m.ID), g.plural, g.needs)
	}
	return nil
}
