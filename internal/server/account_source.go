package server

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"

	"uipath-adapter/internal/auth"
	pb "uipath-adapter/proto"
)

// UiPathAccountSource 实现 AccountSourceService
type UiPathAccountSource struct {
	pb.UnimplementedAccountSourceServiceServer

	baseAccounts []*BaseAccount
	sessions     []*SessionAccount
	mu           sync.RWMutex

	storageClient pb.StorageServiceClient
}

// BaseAccount 基础账号（用于创建多个 session）
type BaseAccount struct {
	Email    string
	Password string
	OrgID    string
	TenantID string
}

// SessionAccount 会话账号
type SessionAccount struct {
	ID           string
	Email        string
	Password     string
	OrgID        string
	TenantID     string
	AccessToken  string
	RefreshToken string
	UpstreamURL  string
	ExpiresAt    time.Time
	Active       bool
}

// NewUiPathAccountSource 创建账号源
func NewUiPathAccountSource(storageClient pb.StorageServiceClient) *UiPathAccountSource {
	return &UiPathAccountSource{
		baseAccounts:  []*BaseAccount{},
		sessions:      []*SessionAccount{},
		storageClient: storageClient,
	}
}

// AddBaseAccount 添加基础账号
func (s *UiPathAccountSource) AddBaseAccount(email, password, orgID, tenantID string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.baseAccounts = append(s.baseAccounts, &BaseAccount{
		Email:    email,
		Password: password,
		OrgID:    orgID,
		TenantID: tenantID,
	})

	log.Printf("📋 Added base account: %s (org=%s, tenant=%s)", email, orgID, tenantID)
}

// ListAccounts 列出所有活跃会话
func (s *UiPathAccountSource) ListAccounts(ctx context.Context, req *pb.ListAccountsRequest) (*pb.ListAccountsResponse, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var accounts []*pb.AccountInfo
	for _, sess := range s.sessions {
		if sess.Active && time.Now().Before(sess.ExpiresAt) {
			accounts = append(accounts, &pb.AccountInfo{
				AccountId: sess.ID,
				Credentials: map[string]string{
					"access_token": sess.AccessToken,
					"upstream_url": sess.UpstreamURL,
				},
				Metadata: map[string]string{
					"email":     sess.Email,
					"org_id":    sess.OrgID,
					"tenant_id": sess.TenantID,
				},
				ExpiresAt: sess.ExpiresAt.Unix(),
				Quota: &pb.AccountQuota{
					MonthlyLimit: 1000000,
					Used:         0,
					RpmLimit:     60,
				},
			})
		}
	}

	log.Printf("📋 Listed %d active accounts", len(accounts))
	return &pb.ListAccountsResponse{Accounts: accounts}, nil
}

// RefreshAccount 刷新账号 token
func (s *UiPathAccountSource) RefreshAccount(ctx context.Context, req *pb.RefreshAccountRequest) (*pb.RefreshAccountResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var sess *SessionAccount
	for _, s := range s.sessions {
		if s.ID == req.AccountId {
			sess = s
			break
		}
	}

	if sess == nil {
		return &pb.RefreshAccountResponse{Success: false}, nil
	}

	log.Printf("🔄 Refreshing account %s (%s)", sess.ID, sess.Email)

	authMgr, err := auth.NewUiPathAuth(sess.Email, sess.Password)
	if err != nil {
		return &pb.RefreshAccountResponse{Success: false}, err
	}

	// 优先用 refresh_token 续期（快、不依赖密码/MFA）；失败则回退到全量 4 阶段 OAuth
	var tokens *auth.TokenResponse
	if sess.RefreshToken != "" {
		tokens, err = authMgr.RefreshToken(ctx, sess.RefreshToken)
		if err != nil {
			log.Printf("⚠️  refresh_token 续期失败，回退全量认证: %s", truncateForLog(err.Error(), 200))
			tokens = nil
		}
	}
	if tokens == nil {
		tokens, err = authMgr.Authenticate(ctx)
	}
	if err != nil || tokens == nil {
		log.Printf("❌ Failed to refresh %s: %s", sess.Email, truncateForLog(err.Error(), 200))
		sess.Active = false
		return &pb.RefreshAccountResponse{Success: false}, err
	}

	sess.AccessToken = tokens.AccessToken
	if tokens.RefreshToken != "" {
		sess.RefreshToken = tokens.RefreshToken
	}
	if tokens.UpstreamURL != "" {
		sess.UpstreamURL = tokens.UpstreamURL
	}
	if tokens.ExpiresIn > 0 {
		sess.ExpiresAt = time.Now().Add(time.Duration(tokens.ExpiresIn) * time.Second)
	}
	sess.Active = true

	// 保存到数据库
	if s.storageClient != nil {
		s.saveToStorage(ctx, sess)
	}

	log.Printf("✅ Refreshed account %s", sess.ID)

	return &pb.RefreshAccountResponse{
		Success: true,
		NewCredentials: map[string]string{
			"access_token": sess.AccessToken,
			"upstream_url": sess.UpstreamURL,
		},
		ExpiresAt: sess.ExpiresAt.Unix(),
	}, nil
}

// HealthCheck 健康检查
func (s *UiPathAccountSource) HealthCheck(ctx context.Context, req *pb.AccountHealthCheckRequest) (*pb.AccountHealthCheckResponse, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var sess *SessionAccount
	for _, s := range s.sessions {
		if s.ID == req.AccountId {
			sess = s
			break
		}
	}

	if sess == nil {
		return &pb.AccountHealthCheckResponse{
			Status:  "not_found",
			Details: "Account not found",
		}, nil
	}

	if !sess.Active {
		return &pb.AccountHealthCheckResponse{
			Status:  "inactive",
			Details: "Account marked as inactive",
		}, nil
	}

	if time.Now().After(sess.ExpiresAt) {
		return &pb.AccountHealthCheckResponse{
			Status:  "expired",
			Details: fmt.Sprintf("Token expired at %s", sess.ExpiresAt),
		}, nil
	}

	return &pb.AccountHealthCheckResponse{
		Status:  "healthy",
		Details: fmt.Sprintf("Expires in %s", time.Until(sess.ExpiresAt).Round(time.Minute)),
	}, nil
}

// SupplyAccounts 补充账号
func (s *UiPathAccountSource) SupplyAccounts(ctx context.Context, req *pb.SupplyAccountsRequest) (*pb.SupplyAccountsResponse, error) {
	log.Printf("📥 Supply request: count=%d, reason=%s", req.Count, req.Reason)

	s.mu.Lock()
	defer s.mu.Unlock()

	var supplied []*pb.AccountInfo

	// 策略1: 尝试从数据库恢复已存在的会话
	if s.storageClient != nil {
		for _, base := range s.baseAccounts {
			if len(supplied) >= int(req.Count) {
				break
			}

			loadResp, err := s.storageClient.LoadAuthState(ctx, &pb.LoadAuthStateRequest{
				Email:    base.Email,
				OrgId:    base.OrgID,
				TenantId: base.TenantID,
			})

			if err == nil && loadResp.Found {
				// 不要恢复已过期的 token：否则客户端拿到的是一个立刻失效的账号
				if loadResp.ExpiresAt > 0 && time.Unix(loadResp.ExpiresAt, 0).Before(time.Now()) {
					log.Printf("⏭️  Stored token for %s already expired, skipping restore", base.Email)
					continue
				}
				sess := &SessionAccount{
					ID:           fmt.Sprintf("%s-%d", base.Email, time.Now().Unix()),
					Email:        base.Email,
					Password:     base.Password,
					OrgID:        base.OrgID,
					TenantID:     base.TenantID,
					AccessToken:  loadResp.AccessToken,
					RefreshToken: loadResp.RefreshToken,
					UpstreamURL:  loadResp.UpstreamUrl,
					ExpiresAt:    time.Unix(loadResp.ExpiresAt, 0),
					Active:       true,
				}

				s.sessions = append(s.sessions, sess)
				supplied = append(supplied, sess.toProto())
				log.Printf("🔄 Restored session from storage: %s", sess.ID)
			}
		}
	}

	// 策略2: 创建新会话
	for len(supplied) < int(req.Count) {
		base := s.selectBaseAccount()
		if base == nil {
			log.Printf("⚠️  No more base accounts available")
			break
		}

		log.Printf("🆕 Creating new session for %s", base.Email)

		authMgr, err := auth.NewUiPathAuth(base.Email, base.Password)
		if err != nil {
			log.Printf("❌ Failed to create auth manager: %v", err)
			break
		}

		tokens, err := authMgr.Authenticate(ctx)
		if err != nil {
			log.Printf("❌ Failed to authenticate %s: %s", base.Email, truncateForLog(err.Error(), 200))
			// 认证失败就停止本轮补号——不要立即重试同一个账号（会形成紧密重试循环狂打 UiPath，
			// 曾一次跑出上万次尝试、把日志撑到 GB 级并触发上游限流）。水位监控下个 tick 自然重试，相当于退避。
			break
		}

		sess := &SessionAccount{
			ID:           fmt.Sprintf("%s-%d", base.Email, time.Now().Unix()),
			Email:        base.Email,
			Password:     base.Password,
			OrgID:        base.OrgID,
			TenantID:     base.TenantID,
			AccessToken:  tokens.AccessToken,
			RefreshToken: tokens.RefreshToken,
			UpstreamURL:  tokens.UpstreamURL,
			ExpiresAt:    time.Now().Add(time.Duration(tokens.ExpiresIn) * time.Second),
			Active:       true,
		}

		s.sessions = append(s.sessions, sess)
		supplied = append(supplied, sess.toProto())

		// 保存到数据库
		if s.storageClient != nil {
			s.saveToStorage(ctx, sess)
		}

		log.Printf("✅ Created session %s", sess.ID)
	}

	log.Printf("✅ Supplied %d accounts (requested %d)", len(supplied), req.Count)

	return &pb.SupplyAccountsResponse{
		SuppliedCount: int32(len(supplied)),
		Accounts:      supplied,
		Message:       fmt.Sprintf("Created %d new sessions", len(supplied)),
	}, nil
}

// Helper methods

func (s *UiPathAccountSource) selectBaseAccount() *BaseAccount {
	if len(s.baseAccounts) == 0 {
		return nil
	}
	// 简单轮询
	return s.baseAccounts[len(s.sessions)%len(s.baseAccounts)]
}

// truncateForLog 截断过长的错误字符串，避免 auth 失败时把整段 URL/HTML 刷进日志（曾撑爆 /tmp）。
func truncateForLog(s string, n int) string {
	if len(s) > n {
		return s[:n] + "...(truncated)"
	}
	return s
}

func (s *SessionAccount) toProto() *pb.AccountInfo {
	return &pb.AccountInfo{
		AccountId: s.ID,
		Credentials: map[string]string{
			"access_token": s.AccessToken,
			"upstream_url": s.UpstreamURL,
		},
		Metadata: map[string]string{
			"email":     s.Email,
			"org_id":    s.OrgID,
			"tenant_id": s.TenantID,
		},
		ExpiresAt: s.ExpiresAt.Unix(),
		Quota: &pb.AccountQuota{
			MonthlyLimit: 1000000,
			Used:         0,
			RpmLimit:     60,
		},
	}
}

func (s *UiPathAccountSource) saveToStorage(ctx context.Context, sess *SessionAccount) {
	_, err := s.storageClient.SaveAuthState(ctx, &pb.SaveAuthStateRequest{
		Email:        sess.Email,
		OrgId:        sess.OrgID,
		TenantId:     sess.TenantID,
		AccessToken:  sess.AccessToken,
		RefreshToken: sess.RefreshToken,
		ExpiresAt:    sess.ExpiresAt.Unix(),
		UpstreamUrl:  sess.UpstreamURL,
	})

	if err != nil {
		log.Printf("⚠️  Failed to save to storage: %v", err)
	}
}
