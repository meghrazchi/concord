package httpapi_test

import (
	"context"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

func testContact() *corev1.Contact {
	attributes, err := structpb.NewStruct(map[string]any{"plan": "pro"})
	if err != nil {
		panic(err)
	}
	return &corev1.Contact{
		Id: "ctc_1", Email: "ada@example.com", Status: corev1.ContactStatus_CONTACT_STATUS_PENDING, Attributes: attributes,
		Timezone:   "Europe/Berlin",
		Consent:    &corev1.Consent{Source: "signup_form", Time: timestamppb.New(fixedTime), Ip: "203.0.113.7"},
		CreateTime: timestamppb.New(fixedTime), UpdateTime: timestamppb.New(fixedTime),
	}
}

func testImportJob() *corev1.ImportJob {
	return &corev1.ImportJob{
		Id: "cij_1", Status: corev1.ImportStatus_IMPORT_STATUS_QUEUED, Provenance: corev1.ConsentProvenance_CONSENT_PROVENANCE_KNOWN,
		Errors:     []*corev1.ImportRowError{{Row: 3, Field: "email", Code: "invalid_email"}},
		CreateTime: timestamppb.New(fixedTime),
	}
}

func testAudience() *corev1.Audience {
	filter, err := structpb.NewStruct(map[string]any{"field": "status", "op": "eq", "value": "subscribed"})
	if err != nil {
		panic(err)
	}
	return &corev1.Audience{
		Id: "aun_1", Name: "Subscribers", Kind: corev1.AudienceKind_AUDIENCE_KIND_SEGMENT, Filter: filter,
		CreateTime: timestamppb.New(fixedTime), UpdateTime: timestamppb.New(fixedTime),
	}
}

func (f *fakeCore) UpsertContact(_ context.Context, request *connect.Request[corev1.UpsertContactRequest]) (*connect.Response[corev1.UpsertContactResponse], error) {
	if err := f.record("UpsertContact", request.Header(), request.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.UpsertContactResponse{Contact: testContact(), Created: request.Msg.GetEmail() != "again@example.com"}), nil
}

func (f *fakeCore) GetContact(_ context.Context, request *connect.Request[corev1.GetContactRequest]) (*connect.Response[corev1.GetContactResponse], error) {
	if err := f.record("GetContact", request.Header(), request.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.GetContactResponse{Contact: testContact()}), nil
}

func (f *fakeCore) ListContacts(_ context.Context, request *connect.Request[corev1.ListContactsRequest]) (*connect.Response[corev1.ListContactsResponse], error) {
	if err := f.record("ListContacts", request.Header(), request.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ListContactsResponse{
		Contacts: []*corev1.Contact{testContact()}, Page: &corev1.PageResponse{NextPageToken: "next"},
	}), nil
}

func (f *fakeCore) DeleteContact(_ context.Context, request *connect.Request[corev1.DeleteContactRequest]) (*connect.Response[corev1.DeleteContactResponse], error) {
	if err := f.record("DeleteContact", request.Header(), request.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.DeleteContactResponse{}), nil
}

func (f *fakeCore) IssueConfirmationToken(_ context.Context, request *connect.Request[corev1.IssueConfirmationTokenRequest]) (*connect.Response[corev1.IssueConfirmationTokenResponse], error) {
	if err := f.record("IssueConfirmationToken", request.Header(), request.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.IssueConfirmationTokenResponse{Token: "tok", ExpireTime: timestamppb.New(fixedTime)}), nil
}

func (f *fakeCore) RequestConfirmation(_ context.Context, request *connect.Request[corev1.RequestConfirmationRequest]) (*connect.Response[corev1.RequestConfirmationResponse], error) {
	if err := f.record("RequestConfirmation", request.Header(), request.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.RequestConfirmationResponse{MessageId: "msg_1", ExpireTime: timestamppb.New(fixedTime)}), nil
}

func (f *fakeCore) ExportContact(_ context.Context, request *connect.Request[corev1.ExportContactRequest]) (*connect.Response[corev1.ExportContactResponse], error) {
	if err := f.record("ExportContact", request.Header(), request.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ExportContactResponse{Contact: testContact()}), nil
}

func (f *fakeCore) EraseContact(_ context.Context, request *connect.Request[corev1.EraseContactRequest]) (*connect.Response[corev1.EraseContactResponse], error) {
	if err := f.record("EraseContact", request.Header(), request.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.EraseContactResponse{}), nil
}

func (f *fakeCore) ImportContacts(_ context.Context, request *connect.Request[corev1.ImportContactsRequest]) (*connect.Response[corev1.ImportContactsResponse], error) {
	if err := f.record("ImportContacts", request.Header(), request.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ImportContactsResponse{Job: testImportJob()}), nil
}

func (f *fakeCore) GetImportJob(_ context.Context, request *connect.Request[corev1.GetImportJobRequest]) (*connect.Response[corev1.GetImportJobResponse], error) {
	if err := f.record("GetImportJob", request.Header(), request.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.GetImportJobResponse{Job: testImportJob()}), nil
}

func (f *fakeCore) UpsertAudience(_ context.Context, request *connect.Request[corev1.UpsertAudienceRequest]) (*connect.Response[corev1.UpsertAudienceResponse], error) {
	if err := f.record("UpsertAudience", request.Header(), request.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.UpsertAudienceResponse{Audience: testAudience()}), nil
}

func (f *fakeCore) GetAudience(_ context.Context, request *connect.Request[corev1.GetAudienceRequest]) (*connect.Response[corev1.GetAudienceResponse], error) {
	if err := f.record("GetAudience", request.Header(), request.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.GetAudienceResponse{Audience: testAudience()}), nil
}

func (f *fakeCore) ListAudiences(_ context.Context, request *connect.Request[corev1.ListAudiencesRequest]) (*connect.Response[corev1.ListAudiencesResponse], error) {
	if err := f.record("ListAudiences", request.Header(), request.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ListAudiencesResponse{Audiences: []*corev1.Audience{testAudience()}}), nil
}

func (f *fakeCore) DeleteAudience(_ context.Context, request *connect.Request[corev1.DeleteAudienceRequest]) (*connect.Response[corev1.DeleteAudienceResponse], error) {
	if err := f.record("DeleteAudience", request.Header(), request.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.DeleteAudienceResponse{}), nil
}

func (f *fakeCore) AddAudienceMembers(_ context.Context, request *connect.Request[corev1.AddAudienceMembersRequest]) (*connect.Response[corev1.AddAudienceMembersResponse], error) {
	if err := f.record("AddAudienceMembers", request.Header(), request.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.AddAudienceMembersResponse{Added: int32(len(request.Msg.GetContactIds()))}), nil
}

func (f *fakeCore) RemoveAudienceMembers(_ context.Context, request *connect.Request[corev1.RemoveAudienceMembersRequest]) (*connect.Response[corev1.RemoveAudienceMembersResponse], error) {
	if err := f.record("RemoveAudienceMembers", request.Header(), request.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.RemoveAudienceMembersResponse{Removed: 1}), nil
}

func (f *fakeCore) PreviewSegment(_ context.Context, request *connect.Request[corev1.PreviewSegmentRequest]) (*connect.Response[corev1.PreviewSegmentResponse], error) {
	if err := f.record("PreviewSegment", request.Header(), request.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.PreviewSegmentResponse{Count: 42, Sample: []*corev1.Contact{testContact()}}), nil
}
