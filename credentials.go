package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"

	"github.com/egoist/mygo"
)

const (
	keychainServiceName = "net.liuweifeng.auramail"
	// mygo.Secrets 单条上限为 MaxSecretSize (2560B)，预留余量以安全存放企业长 JWT Token。
	secretChunkSize = 2000
	maxSecretChunks = 16
)

// AccountSecret 保存仅写入系统钥匙串（macOS Keychain）的账号敏感凭据与固定设备身份。
type AccountSecret struct {
	AuthMode        string `json:"authMode"` // oauth | token | ntlm | basic | bearer | eas-basic
	AccessToken     string `json:"accessToken,omitempty"`
	RefreshToken    string `json:"refreshToken,omitempty"`
	ExpiresAt       int64  `json:"expiresAt,omitempty"`
	ClientID        string `json:"clientId,omitempty"`
	ClientSecret    string `json:"clientSecret,omitempty"` // Gmail 桌面应用的客户端密钥，仅钥匙串
	TenantID        string `json:"tenantId,omitempty"`
	Username        string `json:"username,omitempty"`
	Password        string `json:"password,omitempty"`
	DeviceID        string `json:"deviceId,omitempty"`
	PolicyKey       string `json:"policyKey,omitempty"`
	ProtocolVersion string `json:"protocolVersion,omitempty"`
}

// SecretBackend 抽象系统钥匙串读写，便于单元测试注入内存后端。
type SecretBackend interface {
	Get(key string) ([]byte, error)
	Set(key string, value []byte) error
	Delete(key string) error
}

type mygoSecretBackend struct {
	service mygo.SecretsModule
}

func (b mygoSecretBackend) Get(key string) ([]byte, error) {
	return b.service.Get(key)
}

func (b mygoSecretBackend) Set(key string, value []byte) error {
	return b.service.Set(key, value)
}

func (b mygoSecretBackend) Delete(key string) error {
	return b.service.Delete(key)
}

// memorySecretBackend 仅供测试使用。
type memorySecretBackend struct {
	mu   sync.RWMutex
	data map[string][]byte
}

func newMemorySecretBackend() *memorySecretBackend {
	return &memorySecretBackend{data: make(map[string][]byte)}
}

func (m *memorySecretBackend) Get(key string) ([]byte, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	v, ok := m.data[key]
	if !ok {
		return nil, mygo.ErrSecretNotFound
	}
	cp := make([]byte, len(v))
	copy(cp, v)
	return cp, nil
}

func (m *memorySecretBackend) Set(key string, value []byte) error {
	if len(value) > mygo.MaxSecretSize {
		return fmt.Errorf("secret exceeds max size %d", mygo.MaxSecretSize)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := make([]byte, len(value))
	copy(cp, value)
	m.data[key] = cp
	return nil
}

func (m *memorySecretBackend) Delete(key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.data, key)
	return nil
}

// CredentialStore 封装账号凭据的钥匙串读写，支持超长企业 Token 自动分片存储，保证凭据绝不落盘到 SQLite 或 JSON。
type CredentialStore struct {
	backend SecretBackend
}

func newKeychainCredentialStore() *CredentialStore {
	return &CredentialStore{
		backend: mygoSecretBackend{
			service: mygo.Secrets.Service(keychainServiceName),
		},
	}
}

func newCredentialStoreWithBackend(backend SecretBackend) *CredentialStore {
	return &CredentialStore{backend: backend}
}

func accountSecretKey(accountID string) string {
	return "account:" + accountID
}

func accountSecretChunkKey(accountID string, idx int) string {
	return "account:" + accountID + ":chunk:" + strconv.Itoa(idx)
}

type chunkManifest struct {
	Chunks int `json:"chunks"`
}

func (s *CredentialStore) SaveAccountSecret(accountID string, secret AccountSecret) error {
	if accountID == "" {
		return errors.New("账号 ID 不能为空")
	}
	raw, err := json.Marshal(secret)
	if err != nil {
		return fmt.Errorf("序列化凭据失败：%w", err)
	}

	// 先清理旧分片，防止残留
	_ = s.deleteChunks(accountID)

	if len(raw) <= secretChunkSize {
		if err := s.backend.Set(accountSecretKey(accountID), raw); err != nil {
			return fmt.Errorf("写入系统钥匙串失败：%w", err)
		}
		return nil
	}

	chunks := (len(raw) + secretChunkSize - 1) / secretChunkSize
	if chunks > maxSecretChunks {
		return errors.New("凭据体积超出安全上限")
	}
	for i := 0; i < chunks; i++ {
		start := i * secretChunkSize
		end := start + secretChunkSize
		if end > len(raw) {
			end = len(raw)
		}
		if err := s.backend.Set(accountSecretChunkKey(accountID, i), raw[start:end]); err != nil {
			return fmt.Errorf("写入系统钥匙串分片失败：%w", err)
		}
	}
	manifest, _ := json.Marshal(chunkManifest{Chunks: chunks})
	if err := s.backend.Set(accountSecretKey(accountID), manifest); err != nil {
		return fmt.Errorf("写入系统钥匙串索引失败：%w", err)
	}
	return nil
}

func (s *CredentialStore) LoadAccountSecret(accountID string) (AccountSecret, error) {
	if accountID == "" {
		return AccountSecret{}, errors.New("账号 ID 不能为空")
	}
	raw, err := s.backend.Get(accountSecretKey(accountID))
	if err != nil {
		if errors.Is(err, mygo.ErrSecretNotFound) {
			return AccountSecret{}, errors.New("未在系统钥匙串中找到该账号凭据，请重新登录")
		}
		return AccountSecret{}, fmt.Errorf("读取系统钥匙串失败：%w", err)
	}

	var manifest chunkManifest
	if err := json.Unmarshal(raw, &manifest); err == nil && manifest.Chunks > 0 && manifest.Chunks <= maxSecretChunks {
		var combined []byte
		for i := 0; i < manifest.Chunks; i++ {
			part, err := s.backend.Get(accountSecretChunkKey(accountID, i))
			if err != nil {
				return AccountSecret{}, fmt.Errorf("读取系统钥匙串分片失败：%w", err)
			}
			combined = append(combined, part...)
		}
		raw = combined
	}

	var secret AccountSecret
	if err := json.Unmarshal(raw, &secret); err != nil {
		return AccountSecret{}, fmt.Errorf("解析系统钥匙串凭据失败：%w", err)
	}
	return secret, nil
}

func (s *CredentialStore) DeleteAccountSecret(accountID string) error {
	if accountID == "" {
		return nil
	}
	_ = s.deleteChunks(accountID)
	err := s.backend.Delete(accountSecretKey(accountID))
	if errors.Is(err, mygo.ErrSecretNotFound) {
		return nil
	}
	return err
}

func (s *CredentialStore) deleteChunks(accountID string) error {
	raw, err := s.backend.Get(accountSecretKey(accountID))
	if err != nil {
		return nil
	}
	var manifest chunkManifest
	if err := json.Unmarshal(raw, &manifest); err == nil && manifest.Chunks > 0 && manifest.Chunks <= maxSecretChunks {
		for i := 0; i < manifest.Chunks; i++ {
			_ = s.backend.Delete(accountSecretChunkKey(accountID, i))
		}
	}
	return nil
}

// SaveRawSecret 将任意短密钥（如 Local MCP Bearer Token）写入系统钥匙串。
func (s *CredentialStore) SaveRawSecret(key, value string) error {
	if s == nil || s.backend == nil {
		return errors.New("钥匙串存储未初始化")
	}
	if key == "" {
		return errors.New("钥匙串键名不能为空")
	}
	return s.backend.Set(key, []byte(value))
}

// LoadRawSecret 从系统钥匙串读取任意短密钥；未找到时返回 mygo.ErrSecretNotFound。
func (s *CredentialStore) LoadRawSecret(key string) (string, error) {
	if s == nil || s.backend == nil {
		return "", errors.New("钥匙串存储未初始化")
	}
	raw, err := s.backend.Get(key)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// DeleteRawSecret 从系统钥匙串删除指定短密钥（不存在时视为成功）。
func (s *CredentialStore) DeleteRawSecret(key string) error {
	if s == nil || s.backend == nil || key == "" {
		return nil
	}
	err := s.backend.Delete(key)
	if errors.Is(err, mygo.ErrSecretNotFound) {
		return nil
	}
	return err
}
