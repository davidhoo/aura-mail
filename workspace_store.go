package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/egoist/mygo"
)

const workspaceFileName = "workspace.json"

// WorkspaceStore 为前端提供不含凭据的工作区快照持久化。
// 邮箱密码、OAuth token 和 AI API Key 不允许通过此接口写入磁盘。
type WorkspaceStore struct {
	mu   sync.Mutex
	path string
}

func openWorkspaceStore(path string) (*WorkspaceStore, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("workspace store path is empty")
	}
	return &WorkspaceStore{path: path}, nil
}

func (s *WorkspaceStore) resolvePath() error {
	if s.path != "" {
		return nil
	}
	dir, err := mygo.App.Path(mygo.PathUserData)
	if err != nil {
		return err
	}
	s.path = filepath.Join(dir, workspaceFileName)
	return nil
}

// Load 返回上次保存的 JSON 快照。首次运行时返回空字符串。
func (s *WorkspaceStore) Load() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.resolvePath(); err != nil {
		return "", err
	}

	data, err := os.ReadFile(s.path)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if len(data) == 0 {
		return "", nil
	}
	var raw json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return "", err
	}
	return string(raw), nil
}

// Save 原子替换工作区快照，避免应用中断时留下半个 JSON 文件。
func (s *WorkspaceStore) Save(snapshot string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.resolvePath(); err != nil {
		return err
	}

	snapshot = strings.TrimSpace(snapshot)
	if snapshot == "" {
		return errors.New("workspace snapshot is empty")
	}
	var raw json.RawMessage
	if err := json.Unmarshal([]byte(snapshot), &raw); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".workspace-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, s.path)
}
