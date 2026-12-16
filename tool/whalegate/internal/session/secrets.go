package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// 密钥保险箱：把用户在控制台里粘进来的 API key 加密存在本机。
//
// 为什么不直接写回 config.yaml：配置文件是明文的，用户可能把它发给别人、
// 传到网盘、丢进 git；而这个项目的定位是本机自用工具，key 不应该顺手泄漏到
// 那些地方。这里复用已有的 DPAPI sealer（和浏览器 cookie 同一套），磁盘上
// 只有密文，解密绑定当前 Windows 用户。
//
// 文件布局：<vault>/secrets/<platform>.json，内容是 name -> 密文。

// SecretRef 描述一条已保存的密钥，但不含明文。
type SecretRef struct {
	Platform  string    `json:"platform"`
	Name      string    `json:"name"`
	UpdatedAt time.Time `json:"updated_at"`
}

type secretFile struct {
	Platform  string               `json:"platform"`
	UpdatedAt time.Time            `json:"updated_at"`
	Values    map[string]secretVal `json:"values"`
}

type secretVal struct {
	Sealed    string    `json:"sealed"`
	UpdatedAt time.Time `json:"updated_at"`
}

// ErrNoSecret 表示这个 (platform, name) 没有存过密钥。
var ErrNoSecret = errors.New("session: no stored secret")

func (v *Vault) secretPath(platform string) string {
	return filepath.Join(v.dir, "secrets", sanitize(platform)+".json")
}

// SaveSecret 加密保存一条密钥，覆盖同名旧值。
func (v *Vault) SaveSecret(platform, name, value string) error {
	if strings.TrimSpace(platform) == "" {
		return fmt.Errorf("session: platform is required")
	}
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("session: secret name is required")
	}
	if value == "" {
		return fmt.Errorf("session: secret value is empty")
	}
	if v.seal == nil {
		return fmt.Errorf("session: vault has no sealer")
	}
	sealed, err := v.seal.SealString(value)
	if err != nil {
		return fmt.Errorf("session: seal secret: %w", err)
	}

	v.mu.Lock()
	defer v.mu.Unlock()

	dir := filepath.Join(v.dir, "secrets")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("session: create secrets dir: %w", err)
	}
	doc, err := v.readSecretsLocked(platform)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	doc.Values[name] = secretVal{Sealed: sealed, UpdatedAt: now}
	doc.UpdatedAt = now
	return v.writeSecretsLocked(platform, doc)
}

// LoadSecret 返回明文密钥；没有存过时返回 ErrNoSecret。
func (v *Vault) LoadSecret(platform, name string) (string, error) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	doc, err := v.readSecretsLocked(platform)
	if err != nil {
		return "", err
	}
	val, ok := doc.Values[name]
	if !ok || val.Sealed == "" {
		return "", ErrNoSecret
	}
	plain, err := v.seal.OpenString(val.Sealed)
	if err != nil {
		return "", fmt.Errorf("session: open secret %s/%s: %w", platform, name, err)
	}
	return plain, nil
}

// HasSecret 报告是否存过，不解密。
func (v *Vault) HasSecret(platform, name string) bool {
	v.mu.RLock()
	defer v.mu.RUnlock()
	doc, err := v.readSecretsLocked(platform)
	if err != nil {
		return false
	}
	val, ok := doc.Values[name]
	return ok && val.Sealed != ""
}

// DeleteSecret 删除一条密钥；不存在时返回 nil（幂等）。
func (v *Vault) DeleteSecret(platform, name string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	doc, err := v.readSecretsLocked(platform)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if _, ok := doc.Values[name]; !ok {
		return nil
	}
	delete(doc.Values, name)
	if len(doc.Values) == 0 {
		if err := os.Remove(v.secretPath(platform)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	doc.UpdatedAt = time.Now().UTC()
	return v.writeSecretsLocked(platform, doc)
}

// ListSecrets 列出所有已保存的密钥（只有名字和时间，没有明文）。
func (v *Vault) ListSecrets() ([]SecretRef, error) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	dir := filepath.Join(v.dir, "secrets")
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []SecretRef
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		var doc secretFile
		if err := json.Unmarshal(raw, &doc); err != nil {
			continue
		}
		for name, val := range doc.Values {
			out = append(out, SecretRef{
				Platform:  doc.Platform,
				Name:      name,
				UpdatedAt: val.UpdatedAt,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Platform != out[j].Platform {
			return out[i].Platform < out[j].Platform
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// readSecretsLocked 读取一个平台的密钥文件；文件不存在时返回空文档而不是错误。
// 调用方必须已经持有 v.mu。
func (v *Vault) readSecretsLocked(platform string) (*secretFile, error) {
	raw, err := os.ReadFile(v.secretPath(platform))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &secretFile{Platform: platform, Values: map[string]secretVal{}}, nil
		}
		return nil, err
	}
	var doc secretFile
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("session: parse secrets for %s: %w", platform, err)
	}
	if doc.Values == nil {
		doc.Values = map[string]secretVal{}
	}
	if doc.Platform == "" {
		doc.Platform = platform
	}
	return &doc, nil
}

func (v *Vault) writeSecretsLocked(platform string, doc *secretFile) error {
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	// Write-then-rename, like Vault.Save: a crash mid-write must never truncate
	// every saved key for a platform and leave it unparseable.
	tmp := v.secretPath(platform) + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return fmt.Errorf("session: write secrets temp: %w", err)
	}
	if err := os.Rename(tmp, v.secretPath(platform)); err != nil {
		return fmt.Errorf("session: replace secrets: %w", err)
	}
	return nil
}
