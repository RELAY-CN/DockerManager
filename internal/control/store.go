package control

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	bolt "go.etcd.io/bbolt"
)

var buckets = []string{"nodes", "credentials", "clusters", "workloads", "requests", "backups", "backupActive", "backupRequests"}

// Store 持有控制面的排他数据库句柄，调用方负责 Close。
type Store struct{ db *bolt.DB }

// Open 打开事务数据库，其他主控占用同一路径时一秒后失败。
func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	db, err := bolt.Open(path, 0600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		return nil, err
	}
	err = db.Update(func(tx *bolt.Tx) error {
		for _, name := range buckets {
			if _, e := tx.CreateBucketIfNotExists([]byte(name)); e != nil {
				return e
			}
		}
		// 旧凭证按摘要索引，没有节点公钥。升级后禁止沿用旧心跳调度任务。
		nodes, err := all[Node](tx, "nodes")
		if err != nil {
			return err
		}
		for _, n := range nodes {
			if n.Ready && tx.Bucket([]byte("credentials")).Get([]byte(n.ID)) == nil {
				n.Ready = false
				if err := put(tx, "nodes", n.ID, n); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

// Close 关闭存储并释放进程锁。
func (s *Store) Close() error { return s.db.Close() }

func put(tx *bolt.Tx, bucket, id string, value any) error {
	b, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return tx.Bucket([]byte(bucket)).Put([]byte(id), b)
}
func get[T any](tx *bolt.Tx, bucket, id string) (T, error) {
	var v T
	b := tx.Bucket([]byte(bucket)).Get([]byte(id))
	if b == nil {
		return v, errNotFound
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return v, fmt.Errorf("decode %s: %w", bucket, err)
	}
	return v, nil
}
func all[T any](tx *bolt.Tx, bucket string) ([]T, error) {
	values := []T{}
	err := tx.Bucket([]byte(bucket)).ForEach(func(_, b []byte) error {
		var v T
		if e := json.Unmarshal(b, &v); e != nil {
			return e
		}
		values = append(values, v)
		return nil
	})
	return values, err
}
