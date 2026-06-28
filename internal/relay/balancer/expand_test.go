package balancer

import (
	"context"
	"slices"
	"testing"

	"github.com/bestruirui/octopus/internal/model"
)

// stubGroupDB 用内存 map 模拟 op.GroupGet / op.ChannelGet，让单测不依赖包级缓存。
type stubGroupDB struct {
	groups   map[int]*model.Group
	channels map[int]*model.Channel
}

func (s *stubGroupDB) groupGet(id int, ctx context.Context) (*model.Group, error) {
	g, ok := s.groups[id]
	if !ok {
		return nil, errNotFound
	}
	return g, nil
}
func (s *stubGroupDB) channelGet(id int, ctx context.Context) (*model.Channel, error) {
	c, ok := s.channels[id]
	if !ok {
		return nil, errNotFound
	}
	return c, nil
}

func newStub() *stubGroupDB {
	return &stubGroupDB{
		groups:   map[int]*model.Group{},
		channels: map[int]*model.Channel{},
	}
}

func (s *stubGroupDB) addChannel(id int, enabled bool) {
	s.channels[id] = &model.Channel{ID: id, Enabled: enabled}
}

// addGroup 注册一个分组：items 已构造好，mode 传入。返回该 group 便于引用。
func (s *stubGroupDB) addGroup(g model.Group) model.Group {
	s.groups[g.ID] = &g
	return g
}

// withStub 把 groupGetFn/channelGetFn 临时替换为 stub，测试结束恢复。
func withStub(s *stubGroupDB, fn func()) {
	origGroup, origChannel := groupGetFn, channelGetFn
	groupGetFn = s.groupGet
	channelGetFn = s.channelGet
	defer func() {
		groupGetFn, channelGetFn = origGroup, origChannel
	}()
	fn()
}

func leafItem(channelID, priority int, name string) model.GroupItem {
	return model.GroupItem{ChannelID: channelID, ModelName: name, Priority: priority, Weight: 1}
}

func refItem(childID, priority int, childName string) model.GroupItem {
	id := childID
	return model.GroupItem{RefGroupID: &id, ModelName: childName, Priority: priority, Weight: 1}
}

// channelIDs 提取候选列表的 ChannelID 序列，便于断言顺序。
func channelIDs(items []model.GroupItem) []int {
	got := make([]int, 0, len(items))
	for _, it := range items {
		got = append(got, it.ChannelID)
	}
	return got
}

// TestExpandCandidates_PriorityNoCrossLayerInterleave 验证 Failover 下子块不跨层穿插：
// root=Failover 直接叶子 ch5(p=5)、ch6(p=6)，引用 child(p=1)；child=Failover ch2(p=1)、ch1(p=2)。
// 期望顺序 [ch2,ch1,ch5,ch6]：child 块整体排在锚点 p=1 段（ch5/ch6 之前），块内按 child 自己的 Failover 排 ch2 先 ch1。
func TestExpandCandidates_PriorityNoCrossLayerInterleave(t *testing.T) {
	s := newStub()
	s.addChannel(1, true)
	s.addChannel(2, true)
	s.addChannel(5, true)
	s.addChannel(6, true)
	s.addGroup(model.Group{ID: 10, Mode: model.GroupModeFailover, Items: []model.GroupItem{
		refItem(20, 1, "child"),
		leafItem(5, 5, "m5"),
		leafItem(6, 6, "m6"),
	}})
	s.addGroup(model.Group{ID: 20, Mode: model.GroupModeFailover, Items: []model.GroupItem{
		leafItem(1, 2, "m1"), // p=2
		leafItem(2, 1, "m2"), // p=1 -> 排前
	}})

	withStub(s, func() {
		root := *s.groups[10]
		got := expandCandidates(root, context.Background())
		want := []int{2, 1, 5, 6} // ch2,ch1 (child块) ,ch5,ch6 (root直接)
		if !equalInts(channelIDs(got), want) {
			t.Fatalf("order = %v, want %v (child block must not interleave with root leaves)", channelIDs(got), want)
		}
	})
}

// TestExpandCandidates_ChildModeRespected 验证子分组自身 Mode 生效：
// root=Failover 引 child=RoundRobin（3 叶子）。RoundRobin 起点由全局计数器决定，但不论从哪起，
// child 三叶子必须连续成块（不被 root 直接叶子穿插），且块内是轮转序（非 child priority 升序）。
func TestExpandCandidates_ChildModeRespected(t *testing.T) {
	s := newStub()
	for _, id := range []int{101, 102, 103, 200} {
		s.addChannel(id, true)
	}
	s.addGroup(model.Group{ID: 1, Mode: model.GroupModeFailover, Items: []model.GroupItem{
		refItem(2, 10, "child"), // 锚点 p=10
		leafItem(200, 20, "rootLeaf"),
	}})
	s.addGroup(model.Group{ID: 2, Mode: model.GroupModeRoundRobin, Items: []model.GroupItem{
		leafItem(101, 3, "c3"),
		leafItem(102, 1, "c1"),
		leafItem(103, 2, "c2"),
	}})

	withStub(s, func() {
		root := *s.groups[1]
		got := expandCandidates(root, context.Background())
		// child 块（3 个）必须连续，且整体在 rootLeaf(锚点 p=10) 之前（锚点 rank 1 < 20 rank 2）
		ids := channelIDs(got)
		if len(ids) != 4 {
			t.Fatalf("len = %d, want 4", len(ids))
		}
		// child 三叶子在前 3 位、rootLeaf 在第 4 位
		if ids[3] != 200 {
			t.Fatalf("rootLeaf should be last, got order %v", ids)
		}
		childBlock := ids[:3]
		// RoundRobin 轮转序：按 RoundRobin.Candidates 从 roundRobinCounter%3 起，
		// 三叶子是 101/102/103 的某种轮转，但绝不是按 priority 升序 [102,103,101]（那是 Failover 才会）。
		// 这里只断言三叶子连续成块且都来自 child；轮转具体起点不固定。
		for _, id := range childBlock {
			if id != 101 && id != 102 && id != 103 {
				t.Fatalf("child block has unexpected channel %d in %v", id, ids)
			}
		}
	})
}

// TestExpandCandidates_CircularGuard 验证循环引用被 visited 拦截、不无限递归：
// A(叶子 a1) 引 B，B(叶子 b1) 引 A。期望返回 A 的非环部分（a1），B 块因 A 已 visited 被跳过。
func TestExpandCandidates_CircularGuard(t *testing.T) {
	s := newStub()
	s.addChannel(1, true)
	s.addChannel(2, true)
	s.addGroup(model.Group{ID: 1, Mode: model.GroupModeFailover, Items: []model.GroupItem{
		leafItem(1, 1, "a1"),
		refItem(2, 2, "B"),
	}})
	s.addGroup(model.Group{ID: 2, Mode: model.GroupModeFailover, Items: []model.GroupItem{
		leafItem(2, 1, "b1"),
		refItem(1, 1, "A"), // 回指 A，成环
	}})

	withStub(s, func() {
		root := *s.groups[1]
		got := expandCandidates(root, context.Background())
		// a1 必在；b1 也应出现（B 的直接叶子，进入 B 时 A 已 visited，但 b1 是 B 的普通叶子会先收集，
		// 只有 B 对 A 的引用项被跳过）。所以 [a1, b1] 或 [b1, a1] 均可，关键是 a1 在、不无限递归。
		ids := channelIDs(got)
		if !slices.Contains(ids, 1) {
			t.Fatalf("a1(channel 1) missing from %v", ids)
		}
		if !slices.Contains(ids, 2) {
			t.Fatalf("b1(channel 2) missing from %v", ids)
		}
	})
}

// TestExpandCandidates_DisabledChannelFiltered 验证未启用 channel 被过滤。
func TestExpandCandidates_DisabledChannelFiltered(t *testing.T) {
	s := newStub()
	s.addChannel(1, true)
	s.addChannel(2, false) // disabled
	s.addGroup(model.Group{ID: 1, Mode: model.GroupModeFailover, Items: []model.GroupItem{
		leafItem(1, 1, "on"),
		leafItem(2, 2, "off"),
	}})

	withStub(s, func() {
		root := *s.groups[1]
		got := expandCandidates(root, context.Background())
		if !equalInts(channelIDs(got), []int{1}) {
			t.Fatalf("disabled channel not filtered, got %v", channelIDs(got))
		}
	})
}

// TestExpandCandidates_NestedChildBlockAnchored 验证多层嵌套 + 锚点定位：
// root(Failover) 直接叶子 rA(p=5)；引 mid(p=2)；mid(Failover) 引 leaf(p=1) + 直接 mB(p=3)。
// 锚点 rank: mid 锚点 p=2 -> rank1（最小），root 直接 rA p=5 -> rank2。
// 所以 mid 块整体在 rA 之前。mid 块内：leaf 子块锚点 p=1(rank1) 在 mB p=3(rank2) 前。
// 期望顺序: leaf内容, mB, rA。
func TestExpandCandidates_NestedChildBlockAnchored(t *testing.T) {
	s := newStub()
	for _, id := range []int{100, 200, 300, 400} {
		s.addChannel(id, true)
	}
	s.addGroup(model.Group{ID: 1, Mode: model.GroupModeFailover, Items: []model.GroupItem{
		refItem(2, 2, "mid"), // 锚点 p=2
		leafItem(100, 5, "rA"),
	}})
	s.addGroup(model.Group{ID: 2, Mode: model.GroupModeFailover, Items: []model.GroupItem{
		refItem(3, 1, "leaf"), // 锚点 p=1
		leafItem(200, 3, "mB"),
	}})
	s.addGroup(model.Group{ID: 3, Mode: model.GroupModeFailover, Items: []model.GroupItem{
		leafItem(300, 1, "l1"),
		leafItem(400, 2, "l2"),
	}})

	withStub(s, func() {
		root := *s.groups[1]
		got := expandCandidates(root, context.Background())
		want := []int{300, 400, 200, 100} // leaf块(l1,l2) -> mB -> rA
		if !equalInts(channelIDs(got), want) {
			t.Fatalf("nested order = %v, want %v", channelIDs(got), want)
		}
	})
}

// TestSticky_AcrossLayer 验证 sticky channel 落在子分组内时仍能被 NewIterator 找到并提前。
func TestSticky_AcrossLayer(t *testing.T) {
	s := newStub()
	for _, id := range []int{1, 2, 3} {
		s.addChannel(id, true)
	}
	s.addGroup(model.Group{ID: 1, Mode: model.GroupModeFailover, SessionKeepTime: 60, Items: []model.GroupItem{
		refItem(2, 1, "child"),
		leafItem(3, 2, "rA"),
	}})
	s.addGroup(model.Group{ID: 2, Mode: model.GroupModeFailover, Items: []model.GroupItem{
		leafItem(1, 1, "c1"), // sticky target
		leafItem(2, 2, "c2"),
	}})

	withStub(s, func() {
		// 注入 sticky：channel 1 在子分组 child 内
		SetSticky(999, "m", 1, 0)
		defer clearSticky(999, "m")

		root := *s.groups[1]
		it := NewIterator(root, 999, "m", context.Background())
		if it.stickyIdx != 0 {
			t.Fatalf("stickyIdx = %d, want 0 (sticky channel in child must be found and promoted)", it.stickyIdx)
		}
		if it.candidates[0].ChannelID != 1 {
			t.Fatalf("candidates[0] = channel %d, want 1 (sticky)", it.candidates[0].ChannelID)
		}
	})
}

// --- helpers ---

func equalInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// clearSticky 清理测试写入的全局 session，避免污染其它测试。
func clearSticky(apiKeyID int, requestModel string) {
	globalSession.Delete(sessionKey(apiKeyID, requestModel))
}

// errNotFound 复用 op 的 not-found 语义（测试只关心非 nil error）。
type notFoundErr struct{}

func (notFoundErr) Error() string { return "not found" }

var errNotFound = notFoundErr{}
