package login

import (
	"context"

	loginv2 "github.com/latenighthack/social/go/gen/login/v2"
)

// The exported RPCs: readiness, the implementation, a result metric, and internal-error
// redaction (the client sees codes.Internal; the log sees the operation and error type only).

func rpc[Req any, Resp interface{ GetResult() loginv2.LoginResult }](s *service, ctx context.Context, op string, req Req, fn func(context.Context, Req) (Resp, error)) (Resp, error) {
	var zero Resp
	if err := s.ready(); err != nil {
		return zero, err
	}
	resp, err := fn(ctx, req)
	if err != nil {
		return zero, s.internal(op, err)
	}
	s.count(op, resp.GetResult())
	return resp, nil
}

func (s *service) RequestNonce(ctx context.Context, req *loginv2.RequestNonceRequest) (*loginv2.RequestNonceResponse, error) {
	return rpc(s, ctx, "requestNonce", req, s.requestNonce)
}

func (s *service) AuthenticateSocial(ctx context.Context, req *loginv2.AuthenticateSocialRequest) (*loginv2.AuthenticateResponse, error) {
	return rpc(s, ctx, "authenticateSocial", req, s.authenticateSocial)
}

func (s *service) StartPhoneCode(ctx context.Context, req *loginv2.StartPhoneCodeRequest) (*loginv2.StartPhoneCodeResponse, error) {
	return rpc(s, ctx, "startPhoneCode", req, s.startPhoneCode)
}

func (s *service) VerifyPhoneCode(ctx context.Context, req *loginv2.VerifyPhoneCodeRequest) (*loginv2.AuthenticateResponse, error) {
	return rpc(s, ctx, "verifyPhoneCode", req, s.verifyPhoneCode)
}

func (s *service) BeginPasskeyRegistration(ctx context.Context, req *loginv2.BeginPasskeyRegistrationRequest) (*loginv2.BeginPasskeyRegistrationResponse, error) {
	return rpc(s, ctx, "beginPasskeyRegistration", req, s.beginPasskeyRegistration)
}

func (s *service) FinishPasskeyRegistration(ctx context.Context, req *loginv2.FinishPasskeyRegistrationRequest) (*loginv2.AuthenticateResponse, error) {
	return rpc(s, ctx, "finishPasskeyRegistration", req, s.finishPasskeyRegistration)
}

func (s *service) BeginPasskeyAssertion(ctx context.Context, req *loginv2.BeginPasskeyAssertionRequest) (*loginv2.BeginPasskeyAssertionResponse, error) {
	return rpc(s, ctx, "beginPasskeyAssertion", req, s.beginPasskeyAssertion)
}

func (s *service) FinishPasskeyAssertion(ctx context.Context, req *loginv2.FinishPasskeyAssertionRequest) (*loginv2.AuthenticateResponse, error) {
	return rpc(s, ctx, "finishPasskeyAssertion", req, s.finishPasskeyAssertion)
}

func (s *service) CreateAccount(ctx context.Context, req *loginv2.CreateAccountRequest) (*loginv2.CreateAccountResponse, error) {
	return rpc(s, ctx, "createAccount", req, s.createAccount)
}

func (s *service) Bind(ctx context.Context, req *loginv2.BindRequest) (*loginv2.BindResponse, error) {
	return rpc(s, ctx, "bind", req, s.bind)
}

func (s *service) ListMethods(ctx context.Context, req *loginv2.ListMethodsRequest) (*loginv2.ListMethodsResponse, error) {
	return rpc(s, ctx, "listMethods", req, s.listMethods)
}

func (s *service) RemoveMethod(ctx context.Context, req *loginv2.RemoveMethodRequest) (*loginv2.RemoveMethodResponse, error) {
	return rpc(s, ctx, "removeMethod", req, s.removeMethod)
}

func (s *service) PutWrappedKeyring(ctx context.Context, req *loginv2.PutWrappedKeyringRequest) (*loginv2.PutWrappedKeyringResponse, error) {
	return rpc(s, ctx, "putWrappedKeyring", req, s.putWrappedKeyring)
}

func (s *service) GetWrappedKeyring(ctx context.Context, req *loginv2.GetWrappedKeyringRequest) (*loginv2.GetWrappedKeyringResponse, error) {
	return rpc(s, ctx, "getWrappedKeyring", req, s.getWrappedKeyring)
}

func (s *service) SetRecoveryCode(ctx context.Context, req *loginv2.SetRecoveryCodeRequest) (*loginv2.SetRecoveryCodeResponse, error) {
	return rpc(s, ctx, "setRecoveryCode", req, s.setRecoveryCode)
}

func (s *service) RecoverWithCode(ctx context.Context, req *loginv2.RecoverWithCodeRequest) (*loginv2.AuthenticateResponse, error) {
	return rpc(s, ctx, "recoverWithCode", req, s.recoverWithCode)
}
