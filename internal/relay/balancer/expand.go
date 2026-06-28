package balancer

import (
	"context"
	"sort"

	"github.com/bestruirui/octopus/internal/model"
	"github.com/bestruirui/octopus/internal/op"
	"github.com/bestruirui/octopus/internal/utils/log"
)

// 段位偏移常量：把每层 priority 离散化到独立的 BIG 段，子分组块在锚点段内按 SUBBIG 划分子槽，
// 子槽内按块内序号 k 占位。要求单层叶子数 < SUBBIG、总 rank < BIG，否则段位会错位。
// 1e6 * (分组数) 远小于 int 上限，不会溢出。
const (
	expandBIG    = 1_000_000
	expandSUBBIG = 1_000
)

// groupGetFn / channelGetFn 把 op 的缓存读取抽成可替换函数变量，便于单测注入内存实现，
// 不改变 op 包的可见性。生产路径用默认实现（纯缓存读，无 DB）。
var (
	groupGetFn   = func(id int, ctx context.Context) (*model.Group, error) { return op.GroupGet(id, ctx) }
	channelGetFn = func(id int, ctx context.Context) (*model.Channel, error) { return op.ChannelGet(id, ctx) }
)

// expandCandidates 把根分组展开为扁平的启用叶子候选列表：
//   - 递归展开分组引用项（RefGroupID != nil），每个子分组用其自身 Mode 排成一个有序块；
//   - 子分组块整体落在父分组引用项的 priority 锚点段，不跨层穿插；
//   - 过滤未启用 / 不存在的 channel；
//   - visited 防循环引用（A 引 B、B 引 A）导致无限递归，允许菱形引用。
//
// 返回的全是叶子项（ChannelID != 0），Iterator.Item() 直接可用，relay 层无感。
func expandCandidates(root model.Group, ctx context.Context) []model.GroupItem {
	return expandGroup(root, map[int]bool{root.ID: true}, ctx)
}

// refBlock 是一个已按子分组 Mode 排好序的叶子块，anchorPriority 是引用项在父分组中的 priority 锚点。
type refBlock struct {
	anchorPriority int
	items          []model.GroupItem
}

func expandGroup(group model.Group, visited map[int]bool, ctx context.Context) []model.GroupItem {
	var directLeaves []model.GroupItem
	var refBlocks []refBlock

	for _, item := range group.Items {
		if item.RefGroupID != nil {
			child, err := groupGetFn(*item.RefGroupID, ctx)
			if err != nil {
				log.Warnf("group %d references missing group %d, skipped", group.ID, *item.RefGroupID)
				continue
			}
			if visited[child.ID] {
				log.Warnf("circular group reference detected: group %d -> group %d, skipped", group.ID, *item.RefGroupID)
				continue
			}
			childVisited := make(map[int]bool, len(visited)+1)
			for k := range visited {
				childVisited[k] = true
			}
			childVisited[child.ID] = true
			childLeaves := expandGroup(*child, childVisited, ctx)
			if len(childLeaves) == 0 {
				continue
			}
			if len(childLeaves) >= expandSUBBIG {
				// 块内序号 k 需 < SUBBIG 才不与下一子槽重叠；超出时截断以保序，避免乱序。
				log.Warnf("group %d child %d has %d leaves >= SUBBIG %d, truncated to keep block order",
					group.ID, child.ID, len(childLeaves), expandSUBBIG)
				childLeaves = childLeaves[:expandSUBBIG-1]
			}
			refBlocks = append(refBlocks, refBlock{anchorPriority: item.Priority, items: childLeaves})
			continue
		}
		// 普通项：过滤未启用 / 不存在的 channel
		channel, err := channelGetFn(item.ChannelID, ctx)
		if err != nil || !channel.Enabled {
			continue
		}
		directLeaves = append(directLeaves, item)
	}

	// 本层直接叶子按本层 Mode 排序
	sortedDirect := directLeaves
	if len(sortedDirect) > 0 {
		sortedDirect = GetBalancer(group.Mode).Candidates(directLeaves)
		if sortedDirect == nil {
			sortedDirect = directLeaves
		}
	}

	return assignPriorities(sortedDirect, refBlocks)
}

// assignPriorities 用段位偏移给直接叶子与各子块分配 finalPriority，再稳定升序合并。
// 直接叶子按其 priority 的离散 rank 占 BIG 段；子块按锚点 rank + 子槽 * SUBBIG + 块内序号占位。
// 离散 rank 让子块整体落在锚点段、不与不同 priority 的直接叶子穿插；块内序号保子分组 Mode 顺序。
func assignPriorities(sortedDirect []model.GroupItem, refBlocks []refBlock) []model.GroupItem {
	// 收集所有锚点 priority 并离散化为升序 rank（同 priority 同 rank，从 1 起）
	priorities := make([]int, 0, len(sortedDirect)+len(refBlocks))
	for _, item := range sortedDirect {
		priorities = append(priorities, item.Priority)
	}
	for _, rb := range refBlocks {
		priorities = append(priorities, rb.anchorPriority)
	}
	rankOf := rankByPriority(priorities)

	// 同锚点 priority 下多个子块按出现顺序分 subSlot
	subSlotOf := make(map[int]int, len(refBlocks))

	all := make([]model.GroupItem, 0, len(sortedDirect)+countRefItems(refBlocks))
	for _, item := range sortedDirect {
		item.Priority = rankOf[item.Priority] * expandBIG
		all = append(all, item)
	}
	for _, rb := range refBlocks {
		base := rankOf[rb.anchorPriority]*expandBIG + subSlotOf[rb.anchorPriority]*expandSUBBIG
		subSlotOf[rb.anchorPriority]++
		for k, leaf := range rb.items {
			leaf.Priority = base + k
			all = append(all, leaf)
		}
	}

	sort.Slice(all, func(i, j int) bool { return all[i].Priority < all[j].Priority })
	return all
}

func countRefItems(blocks []refBlock) int {
	n := 0
	for _, rb := range blocks {
		n += len(rb.items)
	}
	return n
}

// rankByPriority 把一组 priority 离散化为升序 rank：返回 map[priority]rank，
// 相同 priority 共享同一 rank，rank 从 1 起。例：[10,1,1,5] -> {1:1, 5:2, 10:3}。
func rankByPriority(priorities []int) map[int]int {
	uniq := make(map[int]struct{}, len(priorities))
	for _, p := range priorities {
		uniq[p] = struct{}{}
	}
	sorted := make([]int, 0, len(uniq))
	for p := range uniq {
		sorted = append(sorted, p)
	}
	sort.Ints(sorted)
	rank := make(map[int]int, len(sorted))
	for i, p := range sorted {
		rank[p] = i + 1
	}
	return rank
}
