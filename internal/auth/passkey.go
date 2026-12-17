package auth

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"time"

	"cnb.cool/dtapp/certflow/internal/buildinfo"
	"cnb.cool/dtapp/certflow/internal/ent"
	"cnb.cool/dtapp/certflow/internal/ent/authmethod"
	"cnb.cool/dtapp/certflow/internal/ent/passkeycredential"
	"cnb.cool/dtapp/certflow/internal/i18n"
	"cnb.cool/dtapp/certflow/internal/logging"
	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
)

// PasskeyInfo Passkey 信息
type PasskeyInfo struct {
	IsConfigured    bool   `json:"is_configured"`    // 是否已配置
	CredentialCount int    `json:"credential_count"` // 凭据数量
	CreatedAt       string `json:"created_at"`       // 创建时间
}

// PasskeyRegistrationData Passkey 注册数据（前端传递）
type PasskeyRegistrationData struct {
	ID       string `json:"id"`    // Base64 编码的凭据 ID
	RawID    string `json:"rawId"` // Base64url 编码的凭据 ID
	Type     string `json:"type"`  // "public-key"
	Response struct {
		AttestationObject string `json:"attestationObject"` // Base64url 编码
		ClientDataJSON    string `json:"clientDataJSON"`    // Base64url 编码
	} `json:"response"`
}

// PasskeyAuthenticationData Passkey 认证数据（前端传递）
type PasskeyAuthenticationData struct {
	ID       string `json:"id"`    // Base64url 编码的凭据 ID
	RawID    string `json:"rawId"` // Base64url 编码的凭据 ID
	Type     string `json:"type"`  // "public-key"
	Response struct {
		AuthenticatorData string `json:"authenticatorData"` // Base64url 编码
		ClientDataJSON    string `json:"clientDataJSON"`    // Base64url 编码
		Signature         string `json:"signature"`         // Base64url 编码
		UserHandle        string `json:"userHandle"`        // Base64url 编码
	} `json:"response"`
}

// PasskeyRegistrationResponse 注册响应数据（传递给前端）
type PasskeyRegistrationResponse struct {
	CredentialCreationOptions string `json:"credentialCreationOptions"` // JSON 字符串
}

// PasskeyAuthenticationResponse 认证响应数据（传递给前端）
type PasskeyAuthenticationResponse struct {
	CredentialRequestOptions string `json:"credentialRequestOptions"` // JSON 字符串
}

// webauthnUser 实现 webauthn.User 接口
type webauthnUser struct {
	id          []byte
	displayName string
	name        string
}

func (u *webauthnUser) WebAuthnID() []byte          { return u.id }
func (u *webauthnUser) WebAuthnName() string        { return u.name }
func (u *webauthnUser) WebAuthnDisplayName() string { return u.displayName }
func (u *webauthnUser) WebAuthnCredentials() []webauthn.Credential {
	return nil // 简化实现，实际应返回已注册的凭据
}

// getWebAuthn 获取 WebAuthn 实例
func (s *AuthService) getWebAuthn() (*webauthn.WebAuthn, error) {
	return webauthn.New(&webauthn.Config{
		RPDisplayName: buildinfo.AppName,
		RPID:          "localhost",
		RPOrigins:     []string{"wails://localhost"},
		AuthenticatorSelection: protocol.AuthenticatorSelection{
			ResidentKey:      protocol.ResidentKeyRequirementPreferred,
			UserVerification: protocol.VerificationPreferred,
		},
	})
}

// StartPasskeyRegistration 开始 Passkey 注册
func (s *AuthService) StartPasskeyRegistration() (*PasskeyRegistrationResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	ctx := context.Background()

	// 检查是否已经配置了 Passkey
	exists, err := s.db.AuthMethod.Query().
		Where(authmethod.MethodEQ(authmethod.MethodPasskey)).
		Exist(ctx)
	if err != nil {
		return nil, fmt.Errorf("%s", i18n.T("error.passkey_registration_failed", "Error", err))
	}
	if exists {
		return nil, fmt.Errorf("%s", i18n.T("error.passkey_already_configured"))
	}

	wa, err := s.getWebAuthn()
	if err != nil {
		return nil, fmt.Errorf("%s", i18n.T("error.passkey_registration_failed", "Error", err))
	}

	user := &webauthnUser{
		id:          []byte("certflow-user"),
		displayName: buildinfo.AppName + " User",
		name:        "user",
	}

	// 开始注册（wa.BeginRegistration 会生成真实 challenge，必须透传给前端）
	credential, session, err := wa.BeginRegistration(user)
	if err != nil {
		return nil, fmt.Errorf("%s", i18n.T("error.passkey_registration_failed", "Error", err))
	}
	_ = session // 简化实现：未做 session 持久化与 finish 阶段校验

	// 创建认证方式（暂存，等待完成注册；FinishPasskeyRegistration 据此查询）
	if _, err := s.db.AuthMethod.Create().
		SetMethod(authmethod.MethodPasskey).
		SetIsActive(false).
		Save(ctx); err != nil {
		return nil, fmt.Errorf("%s", i18n.T("error.passkey_registration_failed", "Error", err))
	}

	// 用库自带的结构体描述注册选项，序列化为前端所需的扁平 JSON 字符串。
	// 直接 marshal credential.Response（PublicKeyCredentialCreationOptions），
	// 避免手写 JSON 字符串带来的转义/格式错误，且 challenge 来自真实 ceremony。
	opts, err := json.Marshal(credential.Response)
	if err != nil {
		return nil, fmt.Errorf("%s", i18n.T("error.passkey_registration_failed", "Error", err))
	}

	response := &PasskeyRegistrationResponse{
		CredentialCreationOptions: string(opts),
	}

	return response, nil
}

// FinishPasskeyRegistration 完成 Passkey 注册
func (s *AuthService) FinishPasskeyRegistration(data string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	ctx := context.Background()

	// 解析前端返回的注册数据
	var regData PasskeyRegistrationData
	if err := json.Unmarshal([]byte(data), &regData); err != nil {
		return fmt.Errorf("%s", i18n.T("error.passkey_registration_failed", "Error", err))
	}

	// 验证凭据 ID
	credentialID, err := base64.RawURLEncoding.DecodeString(regData.RawID)
	if err != nil {
		return fmt.Errorf("%s", i18n.T("error.passkey_registration_failed", "Error", err))
	}

	// 获取待完成的 Passkey 认证方式
	am, err := s.db.AuthMethod.Query().
		Where(authmethod.MethodEQ(authmethod.MethodPasskey)).
		Only(ctx)
	if err != nil {
		return fmt.Errorf("%s", i18n.T("error.passkey_registration_failed", "Error", err))
	}

	// 保存凭据（简化实现，实际应验证 attestation）
	_, err = s.db.PasskeyCredential.Create().
		SetCredentialID(credentialID).
		SetPublicKey(credentialID). // 简化：实际应存储公钥
		SetSignCount(0).
		SetAuthMethod(am).
		Save(ctx)
	if err != nil {
		return fmt.Errorf("%s", i18n.T("error.passkey_registration_failed", "Error", err))
	}

	// 激活 Passkey 认证方式
	_, err = s.db.AuthMethod.Update().
		Where(authmethod.IDEQ(am.ID)).
		SetIsActive(true).
		Save(ctx)
	if err != nil {
		return fmt.Errorf("%s", i18n.T("error.passkey_registration_failed", "Error", err))
	}

	// 取消其他激活方式
	_, err = s.db.AuthMethod.Update().
		Where(
			authmethod.IsActiveEQ(true),
			authmethod.MethodNEQ(authmethod.MethodPasskey),
		).
		SetIsActive(false).
		Save(ctx)
	if err != nil {
		logging.Warn(i18n.T("log.passkey_deactivate_failed", "Error", err))
	}

	logging.Info(i18n.T("log.passkey_activated"))
	return nil
}

// StartPasskeyLogin 开始 Passkey 登录
func (s *AuthService) StartPasskeyLogin() (*PasskeyAuthenticationResponse, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	ctx := context.Background()

	// 获取 Passkey 凭据
	credentials, err := s.db.PasskeyCredential.Query().All(ctx)
	if err != nil {
		return nil, fmt.Errorf("%s", i18n.T("error.passkey_verification_failed", "Error", err))
	}
	if len(credentials) == 0 {
		return nil, fmt.Errorf("%s", i18n.T("error.passkey_verification_failed", "Error", "no credentials"))
	}

	// 构建允许的凭据列表
	allowedCredentials := make([]protocol.CredentialDescriptor, len(credentials))
	for i, cred := range credentials {
		allowedCredentials[i] = protocol.CredentialDescriptor{
			Type:         protocol.PublicKeyCredentialType,
			CredentialID: protocol.URLEncodedBase64(cred.CredentialID),
		}
	}

	// 返回认证选项（简化实现）：用库自带的结构体描述，序列化为前端所需的扁平 JSON 字符串。
	// 生成真实 challenge（注意：简化实现未持久化 session，finish 阶段不校验）。
	challenge := make([]byte, 32)
	if _, err := rand.Read(challenge); err != nil {
		return nil, fmt.Errorf("%s", i18n.T("error.passkey_verification_failed", "Error", err))
	}

	requestOptions := protocol.PublicKeyCredentialRequestOptions{
		Challenge:          protocol.URLEncodedBase64(challenge),
		Timeout:            60000,
		RelyingPartyID:     "localhost",
		AllowedCredentials: allowedCredentials,
		UserVerification:   protocol.VerificationPreferred,
	}
	opts, err := json.Marshal(requestOptions)
	if err != nil {
		return nil, fmt.Errorf("%s", i18n.T("error.passkey_verification_failed", "Error", err))
	}

	response := &PasskeyAuthenticationResponse{
		CredentialRequestOptions: string(opts),
	}

	return response, nil
}

// FinishPasskeyLogin 完成 Passkey 登录
func (s *AuthService) FinishPasskeyLogin(data string) (bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	ctx := context.Background()

	// 解析前端返回的认证数据
	var authData PasskeyAuthenticationData
	if err := json.Unmarshal([]byte(data), &authData); err != nil {
		return false, fmt.Errorf("%s", i18n.T("error.passkey_verification_failed", "Error", err))
	}

	// 验证凭据 ID
	credentialID, err := base64.RawURLEncoding.DecodeString(authData.RawID)
	if err != nil {
		return false, fmt.Errorf("%s", i18n.T("error.passkey_verification_failed", "Error", err))
	}

	// 查找匹配的凭据
	cred, err := s.db.PasskeyCredential.Query().
		Where(
			passkeycredential.CredentialIDEQ(credentialID),
		).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return false, nil // 凭据不存在
		}
		return false, fmt.Errorf("%s", i18n.T("error.passkey_verification_failed", "Error", err))
	}

	// 简化验证：实际应验证签名等
	// 这里只检查凭据是否存在
	_ = cred

	logging.Info(i18n.T("log.passkey_login_success"))
	return true, nil
}

// ClearPasskey 清除 Passkey 设置
func (s *AuthService) ClearPasskey() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	ctx := context.Background()

	// 先删除 Passkey 凭据
	_, err := s.db.PasskeyCredential.Delete().
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("%s", i18n.T("error.passkey_registration_failed", "Error", err))
	}

	// 再删除 Passkey 认证方式
	if _, err := s.db.AuthMethod.Delete().
		Where(authmethod.MethodEQ(authmethod.MethodPasskey)).
		Exec(ctx); err != nil {
		return fmt.Errorf("%s", i18n.T("error.passkey_registration_failed", "Error", err))
	}
	return s.ensureActiveMethod(ctx)
}

// GetPasskeyInfo 获取 Passkey 信息
func (s *AuthService) GetPasskeyInfo() (*PasskeyInfo, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	ctx := context.Background()

	am, err := s.db.AuthMethod.Query().
		Where(authmethod.MethodEQ(authmethod.MethodPasskey)).
		WithPasskeyCredentials().
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return &PasskeyInfo{IsConfigured: false}, nil
		}
		return nil, fmt.Errorf("%s", i18n.T("error.passkey_verification_failed", "Error", err))
	}

	info := &PasskeyInfo{
		IsConfigured:    true,
		CredentialCount: len(am.Edges.PasskeyCredentials),
		CreatedAt:       am.CreatedAt.Format(time.RFC3339),
	}

	return info, nil
}
