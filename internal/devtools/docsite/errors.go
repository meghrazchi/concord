package docsite

import (
	"fmt"
	"net/http"
	"sort"
)

const errorsPagePath = "errors.html"

// buildErrors documents the error reason table: the stable codes clients
// branch on, with the status each surface answers.
func buildErrors(src Source) ([]page, error) {
	if len(src.Reasons) == 0 {
		return nil, nil
	}
	reasons := append([]reasonRow(nil), reasonRows(src)...)
	sort.SliceStable(reasons, func(a, b int) bool { return reasons[a].status < reasons[b].status })
	rows := make([][]markup, len(reasons))
	for index, row := range reasons {
		retry := "no"
		if row.retryable {
			retry = "yes"
		}
		rows[index] = []markup{
			element("span", []attr{{"id", "reason-" + row.name}}, code(row.name)),
			text(fmt.Sprintf("%d %s", row.status, http.StatusText(row.status))),
			text(row.smtp),
			text(row.connectCode),
			text(retry),
			text(row.fix),
		}
	}
	body := concat(
		simple("h1", "Errors"),
		paragraphs("Every failure carries a stable reason code. REST answers an RFC 9457 problem document (application/problem+json) whose reason field holds the code; ConnectRPC puts it in a google.rpc.ErrorInfo detail; SMTP submission maps it to a reply code with an enhanced status code; tools return it as the reason of a tool error. Adding a reason is backwards compatible, so treat unknown reasons as their HTTP status class."),
		table("Reason codes", []string{"Reason", "HTTP", "SMTP", "ConnectRPC code", "Retry later", "What to do"}, rows),
	)
	return []page{{path: errorsPagePath, title: "Errors", section: sectionErrors, body: body}}, nil
}

type reasonRow struct {
	name        string
	status      int
	smtp        string
	connectCode string
	retryable   bool
	fix         string
}

func reasonRows(src Source) []reasonRow {
	rows := make([]reasonRow, len(src.Reasons))
	for index, info := range src.Reasons {
		rows[index] = reasonRow{
			name:        string(info.Reason),
			status:      info.HTTPStatus,
			smtp:        fmt.Sprintf("%d %s", info.SMTP.Code, info.SMTP.Enhanced),
			connectCode: info.Code.String(),
			retryable:   info.Retryable,
			fix:         info.Fix,
		}
	}
	return rows
}
