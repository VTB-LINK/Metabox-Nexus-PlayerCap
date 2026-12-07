package qqmusic

// 换歌拍与补取块的取词、取封面尝试（#220，doc/design/qqmusic-async-fetch-220-design.md §6.1～§6.3）：一次尝试在独立 goroutine
// 里依次取词、取封面，结果经通道交回会话，会话在每拍的落地点取。

import (
	"context"
	"time"

	"Metabox-Nexus-PlayerCap/telemetry"
)

// fetchLRCFn、fetchCoverURLFn 是尝试所用的取词、取封面请求。生产恒为 fetchLRC、fetchCoverURL，只有测试替换。
var (
	fetchLRCFn      = fetchLRC
	fetchCoverURLFn = fetchCoverURL
)

// fetchOrigin 是发起时记下的输入（设计 §6.2）：落地时用它，不取落地拍的读数。只含值类型字段，尝试 goroutine 拿的是它的拷贝。
// 不记 assocKey.gen：只有换歌认领推进 gen，而认领先作废在飞的尝试，能落地的结果发起时的 gen 恒等于落地时的。
type fetchOrigin struct {
	fill         bool      // 补取尝试；假为认领尝试
	sid          uint32    // 所查编号：认领尝试为 meta.SongID；补取尝试在 v20.05 置 0
	smid         string    // 所查编号的 songmid
	name, singer string    // 发起那一拍的内存歌名、歌手
	durMs        uint32    // 发起那一拍的时长读数
	heapMid      bool      // 补取尝试的 smid 取自 FindSongMid（RUM 的编号来源）
	start        time.Time // 认领尝试的认领时刻（RUM 的 lyricMs）；补取尝试不用
}

// fetchMsg 是尝试交回的一条结果，带发起时的 seq。
type fetchMsg struct {
	seq                uint64
	cover              bool // 假：取词结果；真：封面结果
	last               bool // 本次尝试的末条
	lines              []lyricLine
	lrcName, lrcSinger string
	err                error
	lyricOK            bool // 封面结果所属尝试的取词是否成功
	coverURL           string
	det                songDetail
}

// fetchJobs 管理一个会话的尝试（设计 §6.2），只由会话 goroutine 读写。每会话至多一个在飞的尝试，末条取走之前都算在飞。
// seq 是会话内单调的尝试代次，每次发起与每次作废都加一；next 只交出 seq 与在飞那次相同的结果。
type fetchJobs struct {
	seq    uint64
	busy   bool
	cancel context.CancelFunc
	ch     chan fetchMsg
	origin fetchOrigin
}

// newFetchJobs 建一个会话的尝试管理。通道容量 2：一次尝试至多两条。
func newFetchJobs() fetchJobs {
	return fetchJobs{ch: make(chan fetchMsg, 2)}
}

// stop 作废在飞的尝试：推进代次、取消其 ctx、取尽通道里已有的结果。Done 异步关闭（设计 §3.3），取消之后仍可能有结果送达，
// 由 next 按代次丢弃。
func (j *fetchJobs) stop() {
	j.seq++
	if j.cancel != nil {
		j.cancel()
		j.cancel = nil
	}
	j.busy = false
	for {
		select {
		case <-j.ch:
		default:
			return
		}
	}
}

// start 发起一次尝试，ctx 由 parent（会话 ctx）派生，会话结束即取消。不调 stop：作废只在换歌认领处、早于发起（设计 §6.2）。
// 认领尝试不看取词成败都取封面，补取尝试取词成功才取（同改动前的同步请求）。
func (j *fetchJobs) start(parent context.Context, o fetchOrigin, cookie string) {
	j.seq++
	j.busy = true
	j.origin = o
	ctx, cancel := context.WithCancel(parent)
	j.cancel = cancel
	ch, seq := j.ch, j.seq
	lrcFn, coverFn := fetchLRCFn, fetchCoverURLFn // 在 go 之前取值：goroutine 运行时不读这两个测试替换点
	go func() {
		defer telemetry.Guard()
		defer cancel() // 正常结束也释放 ctx，免得会话 ctx 的子节点随歌数累积
		// send 交出一条；ctx 已取消即不送，送时与 ctx.Done() 并列，会话不再取时不挂住。
		send := func(m fetchMsg) bool {
			if ctx.Err() != nil {
				return false
			}
			m.seq = seq
			select {
			case ch <- m:
				return true
			case <-ctx.Done():
				return false
			}
		}
		lines, name, singer, err := lrcFn(ctx, o.sid, o.smid, cookie, o.durMs)
		wantCover := !o.fill || err == nil
		if !send(fetchMsg{last: !wantCover, lines: lines, lrcName: name, lrcSinger: singer, err: err}) || !wantCover {
			return
		}
		url, det := coverFn(ctx, o.sid, o.smid)
		send(fetchMsg{cover: true, last: true, lyricOK: err == nil, coverURL: url, det: det})
	}()
}

// inFlight 报告是否有尝试在飞。
func (j *fetchJobs) inFlight() bool { return j.busy }

// next 非阻塞地取在飞那次尝试的下一条结果，过期的（已作废的，或末条取走之后到达的）丢弃后继续取；取到末条即不再在飞。
func (j *fetchJobs) next() (fetchMsg, bool) {
	for {
		select {
		case m := <-j.ch:
			if !j.busy || m.seq != j.seq {
				continue
			}
			if m.last {
				j.busy = false
			}
			return m, true
		default:
			return fetchMsg{}, false
		}
	}
}
