package scriptcrawler

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

const (
	// DefaultDownloadConcurrency is the production bounded download worker
	// width used while keeping strict target_new accounting and serial crawler.v3 IPC.
	DefaultDownloadConcurrency = 2
)

type preparedWorkspace struct {
	dir           string
	workDir       string
	scriptPath    string
	jobPath       string
	meta          Metadata
	feed          Feed
	scriptVersion string
}

// prepareWorkspace captures an immutable script snapshot and job.json inside
// dir (creating dir/work, dir/crawler.py, and dir/job.json). Callers own
// cleanup of dir once preparation succeeds.
func prepareWorkspace(scriptPath, feedID, configJSON, proxyURL, taskID, crawlerID, dir string) (_ preparedWorkspace, err error) {
	source, err := os.ReadFile(scriptPath)
	if err != nil {
		return preparedWorkspace{}, err
	}
	meta, err := ExtractMetadata(string(source))
	if err != nil {
		return preparedWorkspace{}, err
	}
	feed, err := meta.ResolveFeed(feedID)
	if err != nil {
		return preparedWorkspace{}, err
	}
	config := json.RawMessage(configJSON)
	if len(config) == 0 {
		config = json.RawMessage(`{}`)
	}
	if !json.Valid(config) || !strings.HasPrefix(strings.TrimSpace(string(config)), "{") {
		return preparedWorkspace{}, errors.New("config_json must be a JSON object")
	}

	if err = os.MkdirAll(dir, 0o700); err != nil {
		return preparedWorkspace{}, err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(dir)
		}
	}()
	workDir := filepath.Join(dir, "work")
	if err = os.Mkdir(workDir, 0o700); err != nil {
		return preparedWorkspace{}, err
	}
	copiedScript := filepath.Join(dir, "crawler.py")
	if err = os.WriteFile(copiedScript, source, 0o600); err != nil {
		return preparedWorkspace{}, err
	}
	job := Job{
		Protocol:  ProtocolV3,
		TaskID:    taskID,
		CrawlerID: crawlerID,
		FeedID:    feed.ID,
		WorkDir:   workDir,
		Config:    config,
		Network:   JobNetwork{ProxyURL: proxyURL},
	}
	data, err := json.Marshal(job)
	if err != nil {
		return preparedWorkspace{}, err
	}
	jobPath := filepath.Join(dir, "job.json")
	if err = os.WriteFile(jobPath, data, 0o600); err != nil {
		return preparedWorkspace{}, err
	}
	hash := sha256.Sum256(source)
	return preparedWorkspace{
		dir:           dir,
		workDir:       workDir,
		scriptPath:    copiedScript,
		jobPath:       jobPath,
		meta:          meta,
		feed:          feed,
		scriptVersion: hex.EncodeToString(hash[:]),
	}, nil
}
