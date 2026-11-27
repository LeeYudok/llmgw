package gateway

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"time"

	"github.com/leeyudok/llmgw/class"
	"github.com/leeyudok/llmgw/store"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ImportClientsFile 은 옛 clients.json 을 client_keys 로 옮긴다(llm#126·#127). 같은 이름이 이미 DB 에 있으면 건드리지 않는다
// (콘솔에서 고친 값을 파일의 옛 값으로 되돌리지 않게). 넣은 수·건너뛴 수를 돌려준다. 여러 번 돌려도 안전하다.
func ImportClientsFile(db *gorm.DB, path string) (added, skipped int, err error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, err
	}
	var f clientsFile
	if err := json.Unmarshal(b, &f); err != nil {
		return 0, 0, fmt.Errorf("JSON: %w", err)
	}
	if f.Version > clientsFileVersion {
		return 0, 0, fmt.Errorf("version %d 는 지원하지 않음(최대 %d)", f.Version, clientsFileVersion)
	}
	for i, d := range f.Clients {
		if _, err := d.load(); err != nil {
			return added, skipped, fmt.Errorf("항목 %d(%q): %w", i, d.Name, err)
		}
		k := keyFromDynamic(d)
		res := db.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "name"}}, DoNothing: true}).Create(&k)
		if res.Error != nil {
			return added, skipped, fmt.Errorf("%q: %w", d.Name, res.Error)
		}
		if res.RowsAffected == 0 {
			skipped++
		} else {
			added++
		}
	}
	return added, skipped, nil
}

// keyFromDynamic 은 파일 항목을 DB 행으로 바꾼다(dynamicFromKey 의 반대). 파일에만 있던 rotated_at 은 옛 콘솔이
// 적은 KST 문자열이라 읽을 수 있으면 옮긴다.
func keyFromDynamic(d dynamicClient) store.ClientKey {
	k := store.ClientKey{
		Name: d.Name, KeyHash: d.KeyHash, KeyPrefix: d.KeyPrefix, Routes: store.StringList(d.Routes), Passthrough: store.StringList(d.Passthrough),
		RPM: d.RPM, MaxConcurrency: d.MaxConcurrency, MaxQueue: d.MaxQueue, QueueTimeout: d.QueueTimeout, Disabled: d.Disabled, Note: d.Note,
		AllowExternal: d.AllowExternal == nil || *d.AllowExternal, Class: d.Class, CreatedAt: time.Now(),
	}
	if k.Class == "" {
		k.Class = class.Interactive
	}
	if k.Routes == nil {
		k.Routes = store.StringList{}
	}
	if k.Passthrough == nil {
		k.Passthrough = store.StringList{}
	}
	if t, err := time.ParseInLocation(logTSLayout, d.CreatedAt, kstLoc); err == nil {
		k.CreatedAt = t
	}
	if t, err := time.ParseInLocation(logTSLayout, d.RotatedAt, kstLoc); err == nil {
		k.RotatedAt = &t
	}
	return k
}

// ImportLogFile 은 옛 requests.jsonl 을 request_logs 로 옮긴다. 파일을 ts 순으로 정렬한 뒤 DB 의 ts 최댓값보다 뒤인 줄만
// 넣는다 — 그래서 여러 번 돌려도 중복되지 않고, 게이트웨이가 이미 DB 에 쓰기 시작한 뒤에 돌려도 그 앞부분만 채운다.
// 파싱 실패 줄은 건너뛰고 센다.
func ImportLogFile(db *gorm.DB, path string) (added, skipped, bad int, err error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, 0, err
	}
	defer f.Close()
	var rows []store.RequestLog
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var l logLine
		if err := json.Unmarshal(line, &l); err != nil {
			bad++
			continue
		}
		if _, err := time.ParseInLocation(logTSLayout, l.TS, kstLoc); err != nil {
			bad++
			continue
		}
		rows = append(rows, l.row())
	}
	if err := sc.Err(); err != nil && !errors.Is(err, io.EOF) {
		return 0, 0, bad, err
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].TS.Before(rows[j].TS) })
	// max(ts) 집계는 sqlite 가 문자열로 돌려줘 시각으로 못 읽는다 → 최신 행 하나를 모델로 읽는다(PG·sqlite 공통).
	var latest []store.RequestLog
	if err := db.Order("ts desc").Limit(1).Find(&latest).Error; err != nil {
		return 0, 0, bad, err
	}
	start := 0
	if len(latest) == 1 {
		start = sort.Search(len(rows), func(i int) bool { return rows[i].TS.After(latest[0].TS) })
	}
	skipped = start
	rows = rows[start:]
	if len(rows) == 0 {
		return 0, skipped, bad, nil
	}
	if err := db.CreateInBatches(rows, 500).Error; err != nil {
		return 0, skipped, bad, err
	}
	return len(rows), skipped, bad, nil
}
