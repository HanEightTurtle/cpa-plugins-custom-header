package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

const storeVersion = 1
const storeFormat = "custom-header/v1"

func readStore(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("数据文件必须是普通文件，不能是符号链接或设备")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxStoreSize+1))
	if err != nil || len(raw) > maxStoreSize {
		return nil, errors.New("数据文件无法读取或超过大小上限")
	}
	return raw, nil
}

func loadDocument(path string) (document, error) {
	raw, err := readStore(path)
	if os.IsNotExist(err) {
		return emptyDocument(), nil
	}
	if err != nil {
		return document{}, err
	}
	d, err := decodeDocument(raw)
	if err != nil {
		return document{}, err
	}
	return d, nil
}

func decodeDocument(raw []byte) (document, error) {
	root, err := parseObject(raw)
	if err != nil {
		return document{}, errors.New("数据文件不是有效的 JSON 对象")
	}
	var version int
	if json.Unmarshal(root.values["version"], &version) != nil {
		return document{}, errors.New("缺少有效的数据版本")
	}
	if version != storeVersion {
		return document{}, fmt.Errorf("数据版本 %d 不是当前格式 v%d；旧版数据请使用归档插件处理", version, storeVersion)
	}
	var format string
	if json.Unmarshal(root.values["format"], &format) != nil || format != storeFormat {
		return document{}, errors.New("数据文件不是当前插件格式 " + storeFormat)
	}
	var d document
	if json.Unmarshal(raw, &d) != nil || d.Version != version || d.Format != format {
		return document{}, errors.New("数据文件结构不合法")
	}
	if len(d.Records) > maxRecords || len(d.Applied) > 2 || len(d.Latest) > maxRecords {
		return document{}, errors.New("数据集合超过大小上限")
	}
	if d.Records == nil {
		d.Records = make(map[string]record)
	}
	if d.Applied == nil {
		d.Applied = make(map[string]snapshot)
	}
	if d.Latest == nil {
		d.Latest = make(map[string]requestContext)
	}
	if d.Classes == nil {
		d.Classes = make(map[string]classObservation)
	}
	if len(d.Classes) > maxRecords {
		return document{}, errors.New("class observations exceed the size limit")
	}
	for key, item := range d.Classes {
		if err := validateClassObservation(key, item); err != nil {
			return document{}, err
		}
	}
	for id, r := range d.Records {
		if id != r.ID {
			return document{}, errors.New("invalid record key")
		}
		if err := validateCollectedRecord(r); err != nil {
			return document{}, err
		}
	}
	for family, s := range d.Applied {
		if family != s.Record.Family {
			return document{}, errors.New("invalid snapshot family")
		}
		if err := validateConfiguration(s); err != nil {
			return document{}, err
		}
		if enabled, err := configurationEnabled(s.Record); err != nil || !enabled {
			return document{}, errors.New("invalid active snapshot")
		}
	}
	for key, item := range d.Latest {
		if err := validateContext(key, item); err != nil {
			return document{}, err
		}
	}
	if err := d.Gatekeeper.validate(); err != nil {
		return document{}, err
	}
	if err := validateNativeDocument(d); err != nil {
		return document{}, err
	}
	return d, nil
}

func saveDocument(path string, d document, write func(string, []byte) error) error {
	raw, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return err
	}
	if len(raw)+1 > maxStoreSize {
		return errors.New("data file too large")
	}
	return write(path, append(raw, '\n'))
}

func syncedTemp(path string, raw []byte) (string, error) {
	f, err := os.CreateTemp(filepath.Dir(path), ".custom-header-*")
	if err != nil {
		return "", err
	}
	name := f.Name()
	if _, err = f.Write(raw); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err = errors.Join(err, closeErr); err != nil {
		os.Remove(name)
		return "", err
	}
	return name, nil
}

func syncStoreDirectory(path string) error {
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func atomicWrite(path string, raw []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	name, err := syncedTemp(path, raw)
	if err != nil {
		return err
	}
	defer os.Remove(name)
	if err := os.Rename(name, path); err != nil {
		return fmt.Errorf("replace data file: %w", err)
	}
	return syncStoreDirectory(path)
}
