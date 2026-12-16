package httpapi_test

import (
	"context"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

var creditTime = time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)

func (f *fakeCore) GetCredits(_ context.Context, r *connect.Request[corev1.GetCreditsRequest]) (*connect.Response[corev1.GetCreditsResponse], error) {
	if err := f.record("GetCredits", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.GetCreditsResponse{
		Balance: 2500, Currency: "usd", NextExpiryTime: timestamppb.New(creditTime.AddDate(0, 1, 0)), NextExpiryAmount: 500,
	}), nil
}

func (f *fakeCore) ListCreditLedger(_ context.Context, r *connect.Request[corev1.ListCreditLedgerRequest]) (*connect.Response[corev1.ListCreditLedgerResponse], error) {
	if err := f.record("ListCreditLedger", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ListCreditLedgerResponse{
		Entries: []*corev1.CreditEntry{
			{Id: "cre_2", Kind: "reversal", Amount: -500, BalanceAfter: 2500, Currency: "usd", ActorType: "staff", Reason: "Granted twice", Reverses: "cre_1", CreateTime: timestamppb.New(creditTime)},
			{Id: "cre_1", Kind: "gift", Amount: 500, BalanceAfter: 3000, Currency: "usd", ActorType: "staff", Reason: "Goodwill", ExpireTime: timestamppb.New(creditTime.AddDate(0, 1, 0)), CreateTime: timestamppb.New(creditTime)},
		},
		NextPageToken: "next",
	}), nil
}

func (f *fakeCore) CreateCreditCheckoutSession(_ context.Context, r *connect.Request[corev1.CreateCreditCheckoutSessionRequest]) (*connect.Response[corev1.CreateCreditCheckoutSessionResponse], error) {
	if err := f.record("CreateCreditCheckoutSession", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.CreateCreditCheckoutSessionResponse{Url: "https://pay.example/credits"}), nil
}
