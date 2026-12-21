package httpapi

import (
	"encoding/base64"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestIngestInlineMediaExplainsSizeLimits(t *testing.T) {
	mediaBlock := func(size int) string {
		return `{"type":"media","media_type":"text/plain","data":"` +
			base64.StdEncoding.EncodeToString(make([]byte, size)) + `"}`
	}
	requireRejected := func(t *testing.T, blocks []string, want string) {
		t.Helper()
		raw := json.RawMessage("[" + strings.Join(blocks, ",") + "]")
		_, err := ingestInlineMedia(raw, func(pendingAttachment) (uuid.UUID, error) {
			t.Fatal("an oversized request stored an attachment")
			return uuid.Nil, nil
		})
		require.EqualError(t, err, want)
	}
	t.Run("content blocks", func(t *testing.T) {
		text := `{"type":"text","text":"` + strings.Repeat("a", maxContentBlockBytes) + `"}`
		media := `{"type":"media","media_type":"text/plain","data":"YQ==","metadata":{"source":"log"}}`
		requireRejected(t, []string{text, media},
			"non-media blocks and media metadata use 1048617 bytes of JSON, over the 1 MiB limit; "+
				"shorten the content or attach long text as a text/plain file")
	})
	t.Run("one attachment", func(t *testing.T) {
		requireRejected(t, []string{mediaBlock(maxAttachmentBytes + 1)},
			"content block 0: attachment is 10485761 bytes, over the 10 MiB limit")
	})
	t.Run("combined attachments", func(t *testing.T) {
		full := mediaBlock(maxAttachmentBytes)
		last := mediaBlock(maxTotalAttachmentBytes - 2*maxAttachmentBytes + 1)
		requireRejected(t, []string{full, full, last},
			"content block 2: attachments total 25165825 bytes, over the 24 MiB combined limit")
	})
	t.Run("attachment count", func(t *testing.T) {
		requireRejected(t, slices.Repeat([]string{mediaBlock(1)}, maxAttachmentsPerInput+1),
			"too many attachments: limit is 20 per request")
	})
}
