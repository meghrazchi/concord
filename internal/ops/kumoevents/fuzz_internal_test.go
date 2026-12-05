package kumoevents

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

// FuzzDecodeRecords checks that any hook body either fails to decode or
// translates into results the core RPC can carry: valid UTF-8, bounded
// fields, a non-empty event key, and a request that marshals.
func FuzzDecodeRecords(f *testing.F) {
	f.Add([]byte(`{"type":"Bounce","id":"x","sender":"s","recipient":"r","response":{"code":550,"enhanced_code":{"class":5,"subject":1,"detail":1},"content":"c"}}`))
	f.Add([]byte(`[{"type":"Feedback","feedback_report":{"feedback_type":"abuse","original_mail_from":"<a@b>","original_rcpto_to":["x"]}},{"type":"Delivery","recipient":["a","b"]}]`))
	f.Add([]byte(`{"type":"Delivery","response":{"content":"\xff\xfe"},"event_time":"bogus","timestamp":-1}`))
	f.Add([]byte(`[]`))
	f.Fuzz(func(t *testing.T, body []byte) {
		records, err := decode(body)
		if err != nil {
			return
		}
		require.LessOrEqual(t, len(records), MaxRecords)
		results, ignored := translate(records)
		require.Equal(t, len(records), len(results)+int(ignored))
		for _, r := range results {
			require.True(t, strings.HasPrefix(r.GetEventKey(), "kumo:"))
			for _, s := range []string{r.GetReturnPath(), r.GetRecipient(), r.GetDiagnostic(), r.GetFeedbackType()} {
				require.True(t, utf8.ValidString(s))
				require.LessOrEqual(t, len(s), maxField+3)
			}
			require.Less(t, r.GetSmtpCode(), uint32(1000))
		}
		_, err = proto.Marshal(&corev1.RecordDeliveryResultsRequest{Results: results})
		require.NoError(t, err)
	})
}
