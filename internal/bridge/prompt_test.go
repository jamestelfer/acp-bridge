package bridge_test

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/bridge"
	"github.com/jamestelfer/acp-bridge/internal/crush"
)

// visionModels has a current model that accepts images and audio.
var visionModels = crush.Models{
	Current: crush.SelectedModel{Provider: "vertexai", Model: "gemini"},
	Available: []crush.Model{
		{Provider: "vertexai", ID: "gemini", Name: "Gemini", Vision: true, Audio: true},
		{Provider: "vertexai", ID: "vision-only", Name: "Vision Only", Vision: true},
		{Provider: "vertexai", ID: "text-only", Name: "Text Only"},
	},
}

// attachmentBackend is a fake Crush whose prompts finish a turn and whose
// current model accepts images.
func attachmentBackend(t *testing.T) *fakeCrush {
	t.Helper()
	tr := loadTrace(t, "long-text-cancel.sse")
	backend := newFakeCrush(tr.sessionID(t), tr.firstTurn(t, "end_turn"))
	backend.models = visionModels
	return backend
}

func promptBlocks(t *testing.T, conn *acp.ClientSideConnection, sid acp.SessionId, blocks ...acp.ContentBlock) (acp.PromptResponse, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	return conn.Prompt(ctx, acp.PromptRequest{SessionId: sid, Prompt: blocks})
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

// requireInvalidParams asserts err is a JSON-RPC invalid-params error whose
// data mentions want.
func requireInvalidParams(t *testing.T, err error, want string) {
	t.Helper()
	var reqErr *acp.RequestError
	require.ErrorAs(t, err, &reqErr)
	assert.Equal(t, acp.NewInvalidParams(nil).Code, reqErr.Code)
	assert.Contains(t, string(reqErr.Data), want)
}

func TestInitializeAdvertisesTheContentTheBridgeForwards(t *testing.T) {
	t.Parallel()
	conn := connect(t, newFakeCrush("s1", nil), &editor{})

	caps := initialize(t, conn).AgentCapabilities.PromptCapabilities

	assert.True(t, caps.Image, "images are sent to Crush as attachments")
	assert.True(t, caps.EmbeddedContext, "embedded resources are sent to Crush as attachments")
	assert.True(t, caps.Audio, "audio is sent to Crush as attachments")
}

func TestImagePromptReachesCrushAsAnAttachment(t *testing.T) {
	t.Parallel()
	backend := attachmentBackend(t)
	conn := connect(t, backend, &editor{})
	sid := start(t, conn)

	img := acp.ImageBlock(b64("PNG"), "image/png")
	uri := "file:///work/proj/logo.png"
	img.Image.Uri = &uri
	resp, err := promptBlocks(t, conn, sid, acp.TextBlock(tcpPrompt), img)
	require.NoError(t, err)

	assert.Equal(t, acp.StopReasonEndTurn, resp.StopReason)
	assert.Equal(t, []string{tcpPrompt}, backend.prompts)
	assert.Equal(t, [][]crush.Attachment{{{
		FilePath: filepath.FromSlash("/work/proj/logo.png"),
		FileName: "logo.png",
		MimeType: "image/png",
		Content:  []byte("PNG"),
	}}}, backend.attachments)
}

func TestImageWithoutAURIIsNamedForItsType(t *testing.T) {
	t.Parallel()
	backend := attachmentBackend(t)
	conn := connect(t, backend, &editor{})
	sid := start(t, conn)

	_, err := promptBlocks(t, conn, sid, acp.TextBlock(tcpPrompt), acp.ImageBlock(b64("JPG"), "image/jpeg"))
	require.NoError(t, err)

	require.Len(t, backend.attachments, 1)
	assert.Equal(t, []crush.Attachment{{FileName: "image", MimeType: "image/jpeg", Content: []byte("JPG")}},
		backend.attachments[0])
}

func TestImageWithAnotherURISchemeKeepsTheURIAsItsPath(t *testing.T) {
	t.Parallel()
	backend := attachmentBackend(t)
	conn := connect(t, backend, &editor{})
	sid := start(t, conn)

	img := acp.ImageBlock(b64("PNG"), "image/png")
	uri := "zed:///clipboard/paste.png"
	img.Image.Uri = &uri
	_, err := promptBlocks(t, conn, sid, acp.TextBlock(tcpPrompt), img)
	require.NoError(t, err)

	require.Len(t, backend.attachments, 1)
	assert.Equal(t, []crush.Attachment{{FilePath: uri, FileName: "paste.png", MimeType: "image/png", Content: []byte("PNG")}},
		backend.attachments[0], "images and resources name a non-file URI the same way")
}

func TestEmbeddedTextResourceReachesCrushAsATextAttachment(t *testing.T) {
	t.Parallel()
	backend := attachmentBackend(t)
	conn := connect(t, backend, &editor{})
	sid := start(t, conn)

	goMime := "text/x-go"
	jsonMime := "application/json"
	_, err := promptBlocks(t, conn, sid,
		acp.TextBlock(tcpPrompt),
		acp.ResourceBlock(acp.EmbeddedResourceResource{TextResourceContents: &acp.TextResourceContents{
			Uri: "file:///work/proj/main.go", MimeType: &goMime, Text: "package main",
		}}),
		acp.ResourceBlock(acp.EmbeddedResourceResource{TextResourceContents: &acp.TextResourceContents{
			Uri: "file:///work/proj/config.json", MimeType: &jsonMime, Text: "{}",
		}}),
		acp.ResourceBlock(acp.EmbeddedResourceResource{TextResourceContents: &acp.TextResourceContents{
			Uri: "zed:///agent/rules", Text: "be brief",
		}}),
	)
	require.NoError(t, err)

	require.Len(t, backend.attachments, 1)
	assert.Equal(t, []crush.Attachment{
		{FilePath: filepath.FromSlash("/work/proj/main.go"), FileName: "main.go", MimeType: "text/x-go", Content: []byte("package main")},
		// Crush inlines only text/* attachments; any other type would go to
		// the model as a binary file.
		{FilePath: filepath.FromSlash("/work/proj/config.json"), FileName: "config.json", MimeType: "text/plain", Content: []byte("{}")},
		{FilePath: "zed:///agent/rules", FileName: "rules", MimeType: "text/plain", Content: []byte("be brief")},
	}, backend.attachments[0])
}

func TestEmbeddedBlobResourceIsSentByType(t *testing.T) {
	t.Parallel()
	backend := attachmentBackend(t)
	conn := connect(t, backend, &editor{})
	sid := start(t, conn)

	png := "image/png"
	md := "text/markdown"
	ogg := "audio/ogg; codecs=opus"
	_, err := promptBlocks(t, conn, sid,
		acp.TextBlock(tcpPrompt),
		acp.ResourceBlock(acp.EmbeddedResourceResource{BlobResourceContents: &acp.BlobResourceContents{
			Uri: "file:///work/proj/shot.png", MimeType: &png, Blob: b64("PNG"),
		}}),
		acp.ResourceBlock(acp.EmbeddedResourceResource{BlobResourceContents: &acp.BlobResourceContents{
			Uri: "file:///work/proj/README.md", MimeType: &md, Blob: b64("# hi"),
		}}),
		acp.ResourceBlock(acp.EmbeddedResourceResource{BlobResourceContents: &acp.BlobResourceContents{
			Uri: "file:///work/proj/note.ogg", MimeType: &ogg, Blob: b64("OggS"),
		}}),
	)
	require.NoError(t, err)

	require.Len(t, backend.attachments, 1)
	assert.Equal(t, []crush.Attachment{
		{FilePath: filepath.FromSlash("/work/proj/shot.png"), FileName: "shot.png", MimeType: "image/png", Content: []byte("PNG")},
		{FilePath: filepath.FromSlash("/work/proj/README.md"), FileName: "README.md", MimeType: "text/markdown", Content: []byte("# hi")},
		{FilePath: filepath.FromSlash("/work/proj/note.ogg"), FileName: "note.ogg", MimeType: "audio/ogg", Content: []byte("OggS")},
	}, backend.attachments[0])
}

func TestAudioPromptReachesCrushAsAnAttachment(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ in, want string }{
		"exact":         {"audio/wav", "audio/wav"},
		"other case":    {"Audio/WAV", "audio/wav"},
		"parameterised": {"audio/ogg; codecs=opus", "audio/ogg"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			backend := attachmentBackend(t)
			conn := connect(t, backend, &editor{})
			sid := start(t, conn)

			resp, err := promptBlocks(t, conn, sid, acp.TextBlock(tcpPrompt), acp.AudioBlock(b64("RIFF"), tc.in))
			require.NoError(t, err)

			assert.Equal(t, acp.StopReasonEndTurn, resp.StopReason)
			assert.Equal(t, []string{tcpPrompt}, backend.prompts)
			assert.Equal(t, [][]crush.Attachment{{{
				FileName: "audio",
				MimeType: tc.want,
				Content:  []byte("RIFF"),
			}}}, backend.attachments)
		})
	}
}

// pdfData starts as every PDF does.
const pdfData = "%PDF-1.7\n%\xe2\xe3\xcf\xd3\n"

func pdfBlock(uri, mime string) acp.ContentBlock {
	return acp.ResourceBlock(acp.EmbeddedResourceResource{
		BlobResourceContents: &acp.BlobResourceContents{Uri: uri, MimeType: &mime, Blob: b64(pdfData)},
	})
}

func TestPDFResourceReachesCrushAsAPDFAttachment(t *testing.T) {
	t.Parallel()
	// Crush's provider layer matches "application/pdf" exactly and drops a file
	// of any other spelling without telling the model.
	for name, mime := range map[string]string{
		"exact":         "application/pdf",
		"other case":    "Application/PDF",
		"parameterised": "application/pdf; version=1.7",
		"missing":       "",
		"generic":       "application/octet-stream",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			backend := attachmentBackend(t)
			conn := connect(t, backend, &editor{})
			sid := start(t, conn)

			_, err := promptBlocks(t, conn, sid, acp.TextBlock(tcpPrompt), pdfBlock("file:///work/proj/spec.pdf", mime))
			require.NoError(t, err)

			assert.Equal(t, [][]crush.Attachment{{{
				FilePath: filepath.FromSlash("/work/proj/spec.pdf"),
				FileName: "spec.pdf",
				MimeType: "application/pdf",
				Content:  []byte(pdfData),
			}}}, backend.attachments)
		})
	}
}

func TestPDFWithLeadingBytesBeforeItsHeaderIsAccepted(t *testing.T) {
	t.Parallel()
	backend := attachmentBackend(t)
	conn := connect(t, backend, &editor{})
	sid := start(t, conn)

	mime := "application/pdf"
	_, err := promptBlocks(t, conn, sid, acp.TextBlock(tcpPrompt), acp.ResourceBlock(acp.EmbeddedResourceResource{
		BlobResourceContents: &acp.BlobResourceContents{Uri: "file:///a.pdf", MimeType: &mime, Blob: b64("\xef\xbb\xbf\n" + pdfData)},
	}))

	require.NoError(t, err, "PDF readers accept a header within the first 1024 bytes")
	assert.Len(t, backend.attachments, 1)
}

func TestPDFWithoutAFileNameIsNamedForItsType(t *testing.T) {
	t.Parallel()
	for uri, path := range map[string]string{"": "", "zed:///": "zed:///", "file:///": filepath.FromSlash("/")} {
		t.Run(uri, func(t *testing.T) {
			t.Parallel()
			backend := attachmentBackend(t)
			conn := connect(t, backend, &editor{})
			sid := start(t, conn)

			_, err := promptBlocks(t, conn, sid, acp.TextBlock(tcpPrompt), pdfBlock(uri, "application/pdf"))
			require.NoError(t, err)

			require.Len(t, backend.attachments, 1)
			assert.Equal(t, []crush.Attachment{{
				FilePath: path, FileName: "document.pdf", MimeType: "application/pdf", Content: []byte(pdfData),
			}}, backend.attachments[0])
		})
	}
}

func TestPDFIsRefusedWhenTheModelHasNoVision(t *testing.T) {
	t.Parallel()
	backend := attachmentBackend(t)
	backend.models.Current = crush.SelectedModel{Provider: "vertexai", Model: "text-only"}
	conn := connect(t, backend, &editor{})
	sid := start(t, conn)

	_, err := promptBlocks(t, conn, sid, acp.TextBlock("hi"), pdfBlock("file:///work/proj/spec.pdf", "application/pdf"))

	requireInvalidParams(t, err, "the current model, Text Only, does not accept PDFs; switch to a model with vision, or send the prompt without them")
	assert.Empty(t, backend.prompts, "Crush would drop the PDF without telling the model")
}

// Crush would drop a PDF for a model without vision, so one is sent only when
// Crush says that the session's own model has it.
func TestPDFIsRefusedUnlessTheSessionsModelIsKnownToTakeIt(t *testing.T) {
	t.Parallel()
	const unconfirmed = "Crush did not report whether the current model accepts PDFs"
	cases := map[string]struct {
		change func(*fakeCrush)
		want   string
	}{
		"models not read": {
			change: func(f *fakeCrush) { f.modelsErr = errors.New("no config") },
			want:   unconfirmed,
		},
		"session model not read": {
			change: func(f *fakeCrush) { f.sessionModelErr = errors.New("no session") },
			want:   unconfirmed,
		},
		// The directory's default has vision, but is not known to be the
		// session's model.
		"session model not named": {
			change: func(f *fakeCrush) { f.noSelection = true },
			want:   unconfirmed,
		},
		"unlisted model without vision": {
			change: func(f *fakeCrush) {
				f.pins = map[string]crush.SelectedModel{f.sessionID: {Provider: "custom", Model: "unlisted"}}
			},
			want: "the current model, unlisted, does not accept PDFs",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			backend := attachmentBackend(t)
			tc.change(backend)
			conn := connect(t, backend, &editor{})
			sid := start(t, conn)

			_, err := promptBlocks(t, conn, sid, acp.TextBlock("hi"), pdfBlock("file:///work/proj/spec.pdf", "application/pdf"))

			requireInvalidParams(t, err, tc.want)
			assert.Empty(t, backend.prompts)
		})
	}
}

func TestPDFIsSentToAnUnlistedModelCrushSaysHasVision(t *testing.T) {
	t.Parallel()
	backend := attachmentBackend(t)
	backend.unlisted = []crush.Model{{Provider: "custom", ID: "unlisted", Vision: true}}
	backend.pins = map[string]crush.SelectedModel{backend.sessionID: {Provider: "custom", Model: "unlisted"}}
	conn := connect(t, backend, &editor{})
	sid := start(t, conn)

	_, err := promptBlocks(t, conn, sid, acp.TextBlock(tcpPrompt), pdfBlock("file:///work/proj/spec.pdf", "application/pdf"))

	require.NoError(t, err)
	assert.Len(t, backend.attachments, 1)
}

func TestLoadReplaysTheTextOfAPromptThatCarriedAPDF(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", nil)
	backend.history = trace{[]byte(
		`{"type":"message","payload":{"type":"created","payload":{"id":"u1","role":"user","session_id":"sess-1","parts":[` +
			`{"type":"text","data":{"text":"summarise this"}},` +
			`{"type":"binary","data":{"Path":"/work/proj/spec.pdf","MIMEType":"application/pdf","Data":"` + b64(pdfData) + `"}}]}}}`)}
	backend.stored = []crush.Session{{ID: "sess-1", MessageCount: 1}}
	ed := &editor{}
	conn := connect(t, backend, ed)
	initialize(t, conn)

	_, err := load(t, conn, "sess-1")
	require.NoError(t, err)

	assert.JSONEq(t, asJSON(t, []acp.SessionUpdate{acp.UpdateUserMessageText("summarise this")}), asJSON(t, conversation(ed.snapshot())))
}

func TestResourceLinkIsMentionedInThePromptText(t *testing.T) {
	t.Parallel()
	backend := attachmentBackend(t)
	conn := connect(t, backend, &editor{})
	sid := start(t, conn)

	_, err := promptBlocks(t, conn, sid,
		acp.TextBlock("Review "),
		acp.ResourceLinkBlock("main.go", "file:///work/proj/main.go"),
		acp.TextBlock(" please"),
	)
	require.NoError(t, err)

	assert.Equal(t, []string{"Review [@main.go](file:///work/proj/main.go) please"}, backend.prompts,
		"Crush reads the linked file with its own tools")
	assert.Equal(t, [][]crush.Attachment{nil}, backend.attachments)
}

func TestUnsupportedPromptContentIsRefused(t *testing.T) {
	t.Parallel()
	pdf, zip, generic, wav := "application/pdf", "application/zip", "application/octet-stream", "audio/wav"
	blob := func(uri string, mime *string, data string) acp.ContentBlock {
		return acp.ResourceBlock(acp.EmbeddedResourceResource{
			BlobResourceContents: &acp.BlobResourceContents{Uri: uri, MimeType: mime, Blob: b64(data)},
		})
	}
	cases := map[string]struct {
		blocks []acp.ContentBlock
		want   string
	}{
		"audio that is not base64": {
			blocks: []acp.ContentBlock{acp.TextBlock("hi"), acp.AudioBlock("not base64!", "audio/wav")},
			want:   "base64",
		},
		"audio block of another type": {
			blocks: []acp.ContentBlock{acp.TextBlock("hi"), acp.AudioBlock(b64("x"), "text/plain")},
			want:   "text/plain",
		},
		"audio block with empty subtype": {
			blocks: []acp.ContentBlock{acp.TextBlock("hi"), acp.AudioBlock(b64("x"), "audio/")},
			want:   "audio/",
		},
		"audio block with malformed subtype": {
			blocks: []acp.ContentBlock{acp.TextBlock("hi"), acp.AudioBlock(b64("x"), "audio/wav extra")},
			want:   "audio/wav extra",
		},
		"audio block with extra slash": {
			blocks: []acp.ContentBlock{acp.TextBlock("hi"), acp.AudioBlock(b64("x"), "audio/a/b")},
			want:   "audio/a/b",
		},
		"empty prompt": {
			blocks: []acp.ContentBlock{acp.TextBlock("   ")},
			want:   "a prompt needs text; Crush refuses an empty prompt",
		},
		"audio without text": {
			blocks: []acp.ContentBlock{acp.AudioBlock(b64("RIFF"), "audio/wav")},
			want:   "a prompt needs text; Crush requires a text message to be included with an attachment (image, audio, or PDF)",
		},
		"audio resource without text": {
			blocks: []acp.ContentBlock{blob("file:///work/clip.wav", &wav, "RIFF")},
			want:   "a prompt needs text; Crush requires a text message to be included with an attachment (image, audio, or PDF)",
		},
		"binary resource of another type": {
			blocks: []acp.ContentBlock{acp.TextBlock("hi"), blob("file:///work/src.zip", &zip, "PK")},
			want:   "application/zip",
		},
		"PDF content declared as another type": {
			blocks: []acp.ContentBlock{acp.TextBlock("hi"), blob("file:///work/spec.pdf", &zip, pdfData)},
			want:   "application/zip",
		},
		"generic binary only named as a PDF": {
			blocks: []acp.ContentBlock{acp.TextBlock("hi"), blob("file:///work/spec.pdf", &generic, "PK")},
			want:   "application/octet-stream",
		},
		"untyped binary only named as a PDF": {
			blocks: []acp.ContentBlock{acp.TextBlock("hi"), blob("file:///work/spec.pdf", nil, "PK")},
			want:   "spec.pdf",
		},
		"PDF whose content is not one": {
			blocks: []acp.ContentBlock{acp.TextBlock("hi"), blob("file:///work/spec.pdf", &pdf, "<html>")},
			want:   "not a PDF",
		},
		"empty PDF": {
			blocks: []acp.ContentBlock{acp.TextBlock("hi"), blob("file:///work/spec.pdf", &pdf, "")},
			want:   "not a PDF",
		},
		"PDF without text": {
			blocks: []acp.ContentBlock{blob("file:///work/spec.pdf", &pdf, pdfData)},
			want:   "a prompt needs text; Crush requires a text message to be included with an attachment (image, audio, or PDF)",
		},
		"image that is not base64": {
			blocks: []acp.ContentBlock{acp.TextBlock("hi"), acp.ImageBlock("not base64!", "image/png")},
			want:   "base64",
		},
		"image block of another type": {
			blocks: []acp.ContentBlock{acp.TextBlock("hi"), acp.ImageBlock(b64("x"), "text/plain")},
			want:   "text/plain",
		},
		"image without text": {
			blocks: []acp.ContentBlock{acp.ImageBlock(b64("PNG"), "image/png")},
			want:   "a prompt needs text; Crush requires a text message to be included with an attachment (image, audio, or PDF)",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			backend := attachmentBackend(t)
			logs := &logCapture{}
			conn := connect(t, backend, &editor{}, bridge.WithLogger(logs.logger()))
			sid := start(t, conn)

			_, err := promptBlocks(t, conn, sid, tc.blocks...)

			requireInvalidParams(t, err, tc.want)
			assert.Empty(t, backend.prompts, "Crush never received the prompt")
			rec := logs.find(t, "prompt content refused")
			require.NotNil(t, rec, "the refusal is logged")
			assert.Contains(t, rec["error"], tc.want)
		})
	}
}

func TestImageIsRefusedWhenTheModelCannotSeeIt(t *testing.T) {
	t.Parallel()
	backend := attachmentBackend(t)
	backend.models.Current = crush.SelectedModel{Provider: "vertexai", Model: "text-only"}
	logs := &logCapture{}
	conn := connect(t, backend, &editor{}, bridge.WithLogger(logs.logger()))
	sid := start(t, conn)

	_, err := promptBlocks(t, conn, sid, acp.TextBlock("hi"), acp.ImageBlock(b64("PNG"), "image/png"))

	requireInvalidParams(t, err, "Text Only")
	assert.Empty(t, backend.prompts, "Crush would drop the image without telling the model")
	rec := logs.find(t, "prompt content refused")
	require.NotNil(t, rec, "the refusal is logged")
	assert.Contains(t, rec["error"], "Text Only")
}

func TestSessionWhoseImageWasRefusedIsStillDeletedWhenEmpty(t *testing.T) {
	t.Parallel()
	backend := attachmentBackend(t)
	backend.models.Current = crush.SelectedModel{Provider: "vertexai", Model: "text-only"}
	backend.stored = []crush.Session{{ID: backend.sessionID}}
	srv := serveOne(t, backend)
	sid := start(t, srv.conn)

	_, err := promptBlocks(t, srv.conn, sid, acp.TextBlock("hi"), acp.ImageBlock(b64("PNG"), "image/png"))
	requireInvalidParams(t, err, "Text Only")

	srv.disconnect(t)

	assert.Equal(t, []string{string(sid)}, backend.deletedSessions(), "nothing reached Crush, so the session is empty")
}

func TestImageIsSentWhenTheModelIsUnknown(t *testing.T) {
	t.Parallel()
	backend := attachmentBackend(t)
	backend.models = crush.Models{Current: crush.SelectedModel{Provider: "custom", Model: "unlisted"}}
	conn := connect(t, backend, &editor{})
	sid := start(t, conn)

	_, err := promptBlocks(t, conn, sid, acp.TextBlock(tcpPrompt), acp.ImageBlock(b64("PNG"), "image/png"))

	require.NoError(t, err, "Crush decides when the bridge cannot tell")
	assert.Len(t, backend.attachments, 1)
}

func TestImageIsCheckedAgainstTheSessionsOwnModel(t *testing.T) {
	t.Parallel()
	backend := attachmentBackend(t)
	backend.pins = map[string]crush.SelectedModel{backend.sessionID: {Provider: "vertexai", Model: "text-only"}}
	conn := connect(t, backend, &editor{})
	sid := start(t, conn)

	_, err := promptBlocks(t, conn, sid, acp.TextBlock("hi"), acp.ImageBlock(b64("PNG"), "image/png"))

	requireInvalidParams(t, err, "Text Only")
	assert.Empty(t, backend.prompts, "the directory's default sees images, but this session's model does not")
}

func TestAudioIsRefusedWhenTheModelCannotHearIt(t *testing.T) {
	t.Parallel()
	wav := "audio/wav"
	cases := map[string]acp.ContentBlock{
		"audio block": acp.AudioBlock(b64("RIFF"), wav),
		"audio blob": acp.ResourceBlock(acp.EmbeddedResourceResource{
			BlobResourceContents: &acp.BlobResourceContents{Uri: "file:///work/clip.wav", MimeType: &wav, Blob: b64("RIFF")},
		}),
	}
	for name, block := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			backend := attachmentBackend(t)
			backend.models.Current = crush.SelectedModel{Provider: "vertexai", Model: "vision-only"}
			logs := &logCapture{}
			conn := connect(t, backend, &editor{}, bridge.WithLogger(logs.logger()))
			sid := start(t, conn)

			_, err := promptBlocks(t, conn, sid, acp.TextBlock("hi"), block)

			requireInvalidParams(t, err, "the current model, Vision Only, does not accept audio attachments; switch to a model with audio, or send the prompt without them")
			assert.Empty(t, backend.prompts, "Crush would drop the audio without telling the model")
			rec := logs.find(t, "prompt content refused")
			require.NotNil(t, rec, "the refusal is logged")
			assert.Contains(t, rec["error"], "Vision Only")
		})
	}
}

func TestAudioIsSentWhenTheModelIsUnknown(t *testing.T) {
	t.Parallel()
	backend := attachmentBackend(t)
	backend.models = crush.Models{Current: crush.SelectedModel{Provider: "custom", Model: "unlisted"}}
	conn := connect(t, backend, &editor{})
	sid := start(t, conn)

	_, err := promptBlocks(t, conn, sid, acp.TextBlock(tcpPrompt), acp.AudioBlock(b64("RIFF"), "audio/wav"))

	require.NoError(t, err, "Crush decides when the bridge cannot tell")
	assert.Len(t, backend.attachments, 1)
}

func TestAudioIsCheckedAgainstTheSessionsOwnModel(t *testing.T) {
	t.Parallel()
	backend := attachmentBackend(t)
	backend.pins = map[string]crush.SelectedModel{backend.sessionID: {Provider: "vertexai", Model: "vision-only"}}
	conn := connect(t, backend, &editor{})
	sid := start(t, conn)

	_, err := promptBlocks(t, conn, sid, acp.TextBlock("hi"), acp.AudioBlock(b64("RIFF"), "audio/wav"))

	requireInvalidParams(t, err, "Vision Only")
	assert.Empty(t, backend.prompts, "the directory's default accepts audio, but this session's model does not")
}

// A prompt Crush refuses with a 409 reaches the editor as an internal error
// that says Crush refused it, why, and that it did not run, without the HTTP
// request.
func TestPromptCrushRefusesAsBusyIsExplainedWithoutTheHTTPPath(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	backend := newFakeCrush(tr.sessionID(t), tr.firstTurn(t, "end_turn"))
	backend.promptErr = fmt.Errorf("prompt: %w", &crush.BusyError{
		Method: "POST", Path: "/workspaces/ws-1/agent", Message: "workspace is closing",
	})
	conn := connect(t, backend, &editor{})
	sid := start(t, conn)

	reqErr := promptError(t, conn, sid)

	assert.Equal(t, -32603, reqErr.Code)
	assert.True(t, strings.HasPrefix(reqErr.Message, "crush refused the prompt: workspace is closing"), reqErr.Message)
	assert.Contains(t, reqErr.Message, "send it again")
	assert.NotContains(t, reqErr.Message, "/workspaces")
	assert.NotContains(t, reqErr.Message, "POST")
}

func TestPromptCrushRefusesAsBusyWithNoReasonSaysTheSessionIsBusy(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	backend := newFakeCrush(tr.sessionID(t), tr.firstTurn(t, "end_turn"))
	backend.promptErr = fmt.Errorf("prompt: %w", crush.ErrBusy)
	conn := connect(t, backend, &editor{})
	sid := start(t, conn)

	reqErr := promptError(t, conn, sid)

	assert.Equal(t, "crush refused the prompt: the session is busy. The prompt did not run; send it again.", reqErr.Message)
}

// Crush's reason may end in a full stop; the sentence after it must not double it.
func TestPromptCrushRefusalReasonEndingInAFullStopIsNotDoubled(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	backend := newFakeCrush(tr.sessionID(t), tr.firstTurn(t, "end_turn"))
	backend.promptErr = fmt.Errorf("prompt: %w", &crush.BusyError{Message: "workspace is closing."})
	conn := connect(t, backend, &editor{})
	sid := start(t, conn)

	reqErr := promptError(t, conn, sid)

	assert.Equal(t, "crush refused the prompt: workspace is closing. The prompt did not run; send it again.", reqErr.Message)
}
