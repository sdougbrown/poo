package core_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
)

// pngHead is the head that names a PNG, with a few bytes after it.
var pngHead = append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, 1, 2, 3, 4)

// visionAudioOptions is the vision session's options, with a model that
// reads audio as well as images.
func visionAudioOptions(t *testing.T, tr core.ChatTransport, sink core.RecordSink) core.Options {
	t.Helper()
	opts := visionOptions(t, tr, sink)
	opts.Model.Inputs = append(opts.Model.Inputs, core.ModalityAudio)
	return opts
}

// deliveredImage returns the image block of any delivered user message, and
// whether the delivery happened.
func deliveredImage(sink *recordingSink) (core.ContentBlock, bool) {
	for _, m := range sink.messages() {
		if m.Role != core.RoleUser {
			continue
		}
		for _, block := range m.Content {
			if block.Kind == core.ContentImage {
				return block, true
			}
		}
	}
	return core.ContentBlock{}, false
}

// TestAPromptImageReachesTheModel covers the prompt's attachment: the
// acceptance record carries the picture, and the delivered message carries
// it beside the text.
func TestAPromptImageReachesTheModel(t *testing.T) {
	sink := &recordingSink{}
	s := newTestSession(t, visionOptions(t, scripted([]fakeResponse{{text: "the answer"}}), sink))
	if _, err := s.Prompt(context.Background(), "the look", core.WithAttachments(core.Attachment{
		Modality: core.ModalityImage, MediaType: "image/png", Data: pngHead,
	})); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}

	block, ok := deliveredImage(sink)
	if !ok {
		t.Fatal("the prompt's image did not reach the model's view")
	}
	if block.MediaType != "image/png" || !bytes.Equal(block.Data, pngHead) {
		t.Errorf("the image block is %+v, want the png", block)
	}
	// The prompt's message is recorded with the picture, so a replay
	// delivers what the run delivered.
	found := false
	for _, rec := range sink.allRecords() {
		msg, ok := rec.(*core.MessageRecord)
		if !ok || msg.Role != core.RoleUser {
			continue
		}
		for _, c := range msg.Content {
			if c.Kind == core.ContentImage {
				found = true
			}
		}
	}
	if !found {
		t.Error("the message record carries no image")
	}
}

// TestAMessageImageReachesTheModel covers the message's attachment: a steer
// carries its picture with the acceptance record and the delivery.
func TestAMessageImageReachesTheModel(t *testing.T) {
	sink := &recordingSink{}
	// The first request is held, so the steer lands while the run is still
	// running.
	tr := newGatedTransport(t, fakeResponse{text: "the answer"}.turn())
	s := newTestSession(t, visionOptions(t, tr, sink))
	if _, err := s.Prompt(context.Background(), "start"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	awaitSignal(t, tr.entered, "the first request")
	if _, err := s.Send("look", core.Steer, core.WithAttachments(core.Attachment{
		Modality: core.ModalityImage, MediaType: "image/png", Data: pngHead,
	})); err != nil {
		t.Fatalf("sending the message: %v", err)
	}
	close(tr.release)
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}

	// The acceptance record carries the bytes, so a held input is still
	// one after a restart.
	queued := 0
	for _, rec := range sink.allRecords() {
		if r, ok := rec.(*core.InputQueuedRecord); ok && len(r.Attachments) == 1 {
			queued++
			if r.Attachments[0].MediaType != "image/png" || !bytes.Equal(r.Attachments[0].Data, pngHead) {
				t.Errorf("the acceptance holds %+v, want the png", r.Attachments)
			}
		}
	}
	if queued != 1 {
		t.Fatalf("the log holds %d acceptance records with the image, want 1", queued)
	}
	block, ok := deliveredImage(sink)
	if !ok {
		t.Fatal("the message's image did not reach the model's view")
	}
	if block.MediaType != "image/png" || !bytes.Equal(block.Data, pngHead) {
		t.Errorf("the image block is %+v, want the png", block)
	}
}

// TestTheHistoryNamesTheAttachmentWithoutItsBytes covers the history
// projection: the item carries the attachment's metadata, not its bytes.
func TestTheHistoryNamesTheAttachmentWithoutItsBytes(t *testing.T) {
	sink := &recordingSink{}
	s := newTestSession(t, visionOptions(t, scripted([]fakeResponse{{text: "the answer"}}), sink))
	if _, err := s.Prompt(context.Background(), "the look", core.WithAttachments(core.Attachment{
		Modality: core.ModalityImage, MediaType: "image/png", Data: pngHead,
	})); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}

	page := core.ProjectHistory(sink.allRecords(), 0, core.MaxHistoryLimit)
	for _, item := range page.Items {
		if item.Type != core.HistoryMessage || item.Role != core.RoleUser {
			continue
		}
		if len(item.Attachments) != 1 {
			t.Fatalf("the item carries %+v, want one attachment", item.Attachments)
		}
		meta := item.Attachments[0]
		if meta.Modality != core.ModalityImage || meta.MediaType != "image/png" || meta.Size != len(pngHead) || meta.Hash == "" {
			t.Errorf("the metadata is %+v, want the png's type, size and digest", meta)
		}
		return
	}
	t.Fatal("the history holds no user message item")
}

// TestAnImageTheModelCannotReadIsRefused covers the model's own admission:
// a session whose model reads no images refuses the attachment, and the
// refusal names the model's eyes.
func TestAnImageTheModelCannotReadIsRefused(t *testing.T) {
	s := newTestSession(t, testOptions(t, scripted(nil), &echoTool{}, &recordingSink{}))
	_, err := s.Prompt(context.Background(), "the look", core.WithAttachments(core.Attachment{
		Modality: core.ModalityImage, MediaType: "image/png", Data: pngHead,
	}))
	if err == nil {
		t.Fatal("the session accepted an image the model cannot read")
	}
	if !strings.Contains(err.Error(), "does not read") {
		t.Errorf("the refusal is %q, want it to name the model's eyes", err)
	}
	var unsupported *core.ErrUnsupportedAttachment
	if !errors.As(err, &unsupported) {
		t.Errorf("the refusal is %T, want an ErrUnsupportedAttachment", err)
	}
}

// TestTheAcceptedBytesAreTheSessions covers the ownership: the caller's
// slice is the session's only after it is copied, so a caller that reuses its
// buffer does not change what is delivered.
func TestTheAcceptedBytesAreTheSessions(t *testing.T) {
	sink := &recordingSink{}
	tr := newGatedTransport(t, fakeResponse{text: "the answer"}.turn())
	s := newTestSession(t, visionOptions(t, tr, sink))
	if _, err := s.Prompt(context.Background(), "start"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	awaitSignal(t, tr.entered, "the first request")
	data := append([]byte{}, pngHead...)
	if _, err := s.Send("look", core.Steer, core.WithAttachments(core.Attachment{
		Modality: core.ModalityImage, MediaType: "image/png", Data: data,
	})); err != nil {
		t.Fatalf("sending the message: %v", err)
	}
	// The caller reuses its buffer after the call returned.
	for i := range data {
		data[i] = 0
	}
	close(tr.release)
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
	block, ok := deliveredImage(sink)
	if !ok {
		t.Fatal("the message's image did not reach the model's view")
	}
	if !bytes.Equal(block.Data, pngHead) {
		t.Errorf("the delivered bytes are %x, want the png: the caller's buffer was not copied", block.Data)
	}
}

func TestInputImageCountIsBoundedEvenForTinyImages(t *testing.T) {
	s := newTestSession(t, visionOptions(t, scripted(nil), &recordingSink{}))
	images := make([]core.Attachment, core.MaxInputImages+1)
	for i := range images {
		images[i] = core.Attachment{Modality: core.ModalityImage, Data: pngHead}
	}
	_, err := s.Prompt(context.Background(), "look", core.WithAttachments(images...))
	var invalid *core.ErrInvalidInput
	if !errors.As(err, &invalid) {
		t.Fatalf("too many small images: %v, want invalid input", err)
	}
}

// TestAttachmentsPastTheTotalCapAreRefused covers the aggregate: one input's
// attachments together answer to the same cap one attachment does.
func TestAttachmentsPastTheTotalCapAreRefused(t *testing.T) {
	s := newTestSession(t, visionOptions(t, scripted(nil), &recordingSink{}))
	half := append(append([]byte{}, pngHead...), make([]byte, core.MaxImageBytes/2)...)
	_, err := s.Prompt(context.Background(), "the look", core.WithAttachments(
		core.Attachment{Modality: core.ModalityImage, MediaType: "image/png", Data: half},
		core.Attachment{Modality: core.ModalityImage, MediaType: "image/png", Data: half},
	))
	if err == nil {
		t.Fatal("the session accepted an input whose attachments pass the cap together")
	}
	if !strings.Contains(err.Error(), "in total") {
		t.Errorf("the refusal is %q, want it to name the total", err)
	}
}

// TestTheAudioTotalFollowsTheAudioCap covers the bound's modality: a
// recording between the image and the audio caps passes where the same
// size in images is refused.
func TestTheAudioTotalFollowsTheAudioCap(t *testing.T) {
	// The first request is held, so the run is open while the steer lands,
	// and it settles once released: no state poll decides the window.
	tr := newGatedTransport(t, fakeResponse{text: "the answer"}.turn())
	s := newTestSession(t, visionAudioOptions(t, tr, &recordingSink{}))
	big := make([]byte, core.MaxImageBytes+(1<<20))
	if _, err := s.Prompt(context.Background(), "the sound", core.WithAttachments(
		core.Attachment{Modality: core.ModalityAudio, MediaType: "audio/wav", Data: big},
	)); err != nil {
		t.Fatalf("the audio input was refused: %v", err)
	}
	awaitSignal(t, tr.entered, "the first request")
	// The steer carries two images whose per-attachment sizes pass, but
	// whose total does not.
	half := append(append([]byte{}, pngHead...), make([]byte, core.MaxImageBytes/2+1-len(pngHead))...)
	if _, err := s.Send("the look", core.Steer, core.WithAttachments(
		core.Attachment{Modality: core.ModalityImage, MediaType: "image/png", Data: half},
		core.Attachment{Modality: core.ModalityImage, MediaType: "image/png", Data: half},
	)); err == nil || !strings.Contains(err.Error(), "in total") {
		t.Fatalf("the images' refusal is %v, want the total cap", err)
	}
	close(tr.release)
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
}

// TestAnEmptyAttachmentIsRefused covers the empty data: a declared image with
// nothing in it is not an image.
func TestAnEmptyAttachmentIsRefused(t *testing.T) {
	s := newTestSession(t, visionOptions(t, scripted(nil), &recordingSink{}))
	_, err := s.Prompt(context.Background(), "the look", core.WithAttachments(core.Attachment{
		Modality: core.ModalityImage, MediaType: "image/png",
	}))
	var invalid *core.ErrInvalidInput
	if !errors.As(err, &invalid) {
		t.Fatalf("the refusal is %T, want an ErrInvalidInput", err)
	}
}

// TestAnAttachmentPastTheCapIsRefused covers the size cap.
func TestAnAttachmentPastTheCapIsRefused(t *testing.T) {
	s := newTestSession(t, visionOptions(t, scripted(nil), &recordingSink{}))
	_, err := s.Prompt(context.Background(), "the look", core.WithAttachments(core.Attachment{
		Modality: core.ModalityImage, MediaType: "image/png",
		Data: append(append([]byte{}, pngHead...), make([]byte, core.MaxImageBytes)...),
	}))
	if err == nil {
		t.Fatal("the session accepted an image past the cap")
	}
	if !strings.Contains(err.Error(), "larger than") {
		t.Errorf("the refusal is %q, want it to name the cap", err)
	}
}

// TestAMisdeclaredMediaTypeIsRefused covers the declaration: a type the head does
// not confirm is refused, and the refusal names both.
func TestAMisdeclaredMediaTypeIsRefused(t *testing.T) {
	s := newTestSession(t, visionOptions(t, scripted(nil), &recordingSink{}))
	_, err := s.Prompt(context.Background(), "the look", core.WithAttachments(core.Attachment{
		Modality: core.ModalityImage, MediaType: "image/tiff", Data: pngHead,
	}))
	if err == nil {
		t.Fatal("the session accepted a media type no provider takes")
	}
	if !strings.Contains(err.Error(), "image/tiff") {
		t.Errorf("the refusal is %q, want it to name the type", err)
	}
}
