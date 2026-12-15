package assoc

// 本文件只测读取者取队列行 P 的时长（#291，设计 doc/design/kugou-acappella-duration-291-design.md 4.3、5.1、5.3）：playingRow
// 在认定 P 的同一次扫描里多取 MusicFileDuration；读取者每读到当前 hash 的 P 即记下 {hash, 时长}，会话经 QueueDuration 按 hash
// 取用。用例注释里的「第 N 条」即设计第 7 节的编号；变异自证记在 player/kugou/acapdur_test.go 的文件头。

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"Metabox-Nexus-PlayerCap/player/kugou/kgdb"
)

// durRow 是带 LastPlayedMusicHash 与 MusicFileDuration 两列的播放队列表的一行。
type durRow struct {
	hash, lastPlayed string
	played, dur      kgdb.Value
}

// durTable 建一张播放队列表，列序同 playedTable、其后加 LastPlayedMusicHash 与 MusicFileDuration；withDur 为假即没有后一列。
func durTable(withDur bool, rows ...durRow) *fakeTable {
	t := &fakeTable{name: "PlayQueueAssistItem_0", cols: []string{"MusicFilePath", "LastPlayTime", "LyricKey", "MusicFileHash", "LastPlayedMusicHash"}}
	if withDur {
		t.cols = append(t.cols, "MusicFileDuration")
	}
	for _, r := range rows {
		row := []kgdb.Value{text("张雨生 - 我的未来不是梦.mp3"), r.played, text(""), text(r.hash), text(r.lastPlayed)}
		if withDur {
			row = append(row, r.dur)
		}
		t.rows = append(t.rows, row)
	}
	return t
}

// 第 27 条：playingRow 取时长。P 由 LastPlayedMusicHash 命中（MusicFileHash 为原唱，同 1.2 的实测行），取它的 MusicFileDuration；
// 其后另一命中行时长不同而 LastPlayTime 较小，不取；表里没有该列为 0；值为 NULL 或文本为 0。collect 的结局带上同一个值（磁盘模式
// 经它记下）。现有 P 的认定用例（queueorder_test.go 等）不变。
func TestPlayingRowQueueDuration(t *testing.T) {
	acc, orig := hex32("789fa2c9", 1), hex32("1718b06e", 1) // 伴唱与原唱，前 8 位取自 1.2，其余合成
	for _, c := range []struct {
		name    string
		withDur bool
		dur     kgdb.Value
		want    int64
	}{
		{"P 由 LastPlayedMusicHash 命中", true, integer(310047), 310047},
		{"表里没有该列", false, kgdb.Value{}, 0},
		{"值为 NULL", true, kgdb.Value{}, 0},
		{"值为文本", true, text("310047"), 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			db := newDB(durTable(c.withDur,
				durRow{hash: orig, lastPlayed: acc, played: integer(200), dur: c.dur},
				durRow{hash: acc, lastPlayed: acc, played: integer(100), dur: integer(999000)},
			), lyricInfo())
			p, err := playingRow(db, acc)
			if err != nil || p.played != 200 || p.durMs != c.want {
				t.Fatalf("playingRow = %+v, %v；want P 的 LastPlayTime 200、时长 %d", p, err, c.want)
			}
			col, err := collect(db, acc)
			if err != nil || col.durMs != c.want {
				t.Fatalf("collect 的时长 %d, %v；want %d", col.durMs, err, c.want)
			}
		})
	}
}

// 第 28 条：读取者记下队列行时长。
//   - 磁盘模式：解析成功即记 {hash, 时长}；暂时失败保留原值；解析成功而没有 P 记 0；换 hash 之后只给新 hash 的。
//   - 内存模式：当代次、当前 hash 的队列行读完即记，P 不属于这一次播放（LastPlayTime 很早）也记；过期代次（换 hash 之后才返回的
//     上一首的读）不记。
func TestReaderRecordsQueueDuration(t *testing.T) {
	hA, hB := hex32("aa", 1), hex32("bb", 2)
	want := func(t *testing.T, r *Reader, a, b int64) {
		t.Helper()
		synctest.Wait()
		if gotA, gotB := r.QueueDuration(hA), r.QueueDuration(hB); gotA != a || gotB != b {
			t.Fatalf("QueueDuration(A)=%d、(B)=%d，want %d、%d", gotA, gotB, a, b)
		}
		if got := r.QueueDuration(""); got != 0 {
			t.Fatalf("QueueDuration(\"\")=%d，want 0", got)
		}
	}
	t.Run("磁盘模式", func(t *testing.T) {
		f := &fakeDeps{colFn: func(n int, _ string) (collected, error) {
			switch n {
			case 1:
				return collected{durMs: 310047}, nil
			case 2:
				return collected{}, errTransientStub
			case 3:
				return collected{}, nil
			}
			return collected{durMs: 280111}, nil
		}}
		runReader(t, f, func(t *testing.T, r *Reader) {
			r.SetHash(hA)
			latest(t, r)
			want(t, r, 310047, 0)
			r.SetHash(hA) // 同一 hash 再写入即重新解析：这一次暂时失败
			if res := latest(t, r); res.Kind != KindTransient {
				t.Fatalf("结果 %+v，want 暂时失败", res)
			}
			want(t, r, 310047, 0)
			time.Sleep(backoffMin) // 退避到期重新解析：没有 P
			latest(t, r)
			want(t, r, 0, 0)
			r.SetHash(hB)
			latest(t, r)
			want(t, r, 0, 280111)
		})
	})
	t.Run("内存模式", func(t *testing.T) {
		for _, c := range []struct {
			name  string
			stale bool
		}{{"当代次", false}, {"过期代次", true}} {
			t.Run(c.name, func(t *testing.T) {
				src := &stubMemSource{pid: okConfirmed.PID, status: memStatusOK, snap: memSnapshot{
					Handle: testHandle(1), CurrentSongHash: hA, CLyricPtr: 0x10000, LyricFilePath: `D:\a.lrc`}}
				var gateA, gateB gate
				f := &fakeDeps{
					openMemFn: func(uint32) (memSource, memOpenKind, string, error) { return src, memOpenOK, "fp-queue-dur", nil },
					playingRowFn: func(_ context.Context, _ string, hash string) (playing, error) {
						switch {
						case !c.stale:
							return playing{played: 1, durMs: 310047}, nil
						case hash == hA:
							gateA.wait()
							return playing{played: 1, durMs: 999000}, nil
						}
						gateB.wait()
						return playing{played: 1, durMs: 280111}, nil
					},
				}
				runReader(t, f, func(t *testing.T, r *Reader) {
					gateA.arm()
					gateB.arm()
					defer gateB.release()
					defer gateA.release()
					r.SetHash(hA)
					if !c.stale {
						want(t, r, 310047, 0)
						return
					}
					synctest.Wait() // A 的读已在途
					r.SetHash(hB)
					gateA.release() // A 的读在换到 B 之后才返回
					want(t, r, 0, 0)
					gateB.release()
					want(t, r, 0, 280111)
				})
			})
		}
	})
}
