package handlers

import (
	"context"
	"fmt"
	"net/http"
	"strconv"

	"github.com/bestruirui/octopus/internal/model"
	"github.com/bestruirui/octopus/internal/op"
	"github.com/bestruirui/octopus/internal/server/middleware"
	"github.com/bestruirui/octopus/internal/server/resp"
	"github.com/bestruirui/octopus/internal/server/router"
	"github.com/dlclark/regexp2"
	"github.com/gin-gonic/gin"
)

func init() {
	router.NewGroupRouter("/api/v1/group").
		Use(middleware.Auth()).
		Use(middleware.RequireJSON()).
		AddRoute(
			router.NewRoute("/list", http.MethodGet).
				Handle(getGroupList),
		).
		AddRoute(
			router.NewRoute("/create", http.MethodPost).
				Handle(createGroup),
		).
		AddRoute(
			router.NewRoute("/update", http.MethodPost).
				Handle(updateGroup),
		).
		AddRoute(
			router.NewRoute("/delete/:id", http.MethodDelete).
				Handle(deleteGroup),
		)
	// AddRoute(
	// 	router.NewRoute("/auto-add-item", http.MethodPost).
	// 		Handle(autoAddGroupItem),
	// )
}

func getGroupList(c *gin.Context) {
	groups, err := op.GroupList(c.Request.Context())
	if err != nil {
		resp.Error(c, http.StatusInternalServerError, err.Error())
		return
	}
	resp.Success(c, groups)
}

// validateGroupRefs 校验一组新增的分组引用项：
//  1. 不允许引用自身；
//  2. 被引用的分组必须存在；
//  3. 应用本次新增后，整个引用图不能出现环。
// 当 selfID 为 0（创建场景，分组尚无 ID）时跳过环检测，因为新分组不可能被现存分组引用。
func validateGroupRefs(ctx context.Context, selfID int, items []model.GroupItemAddRequest) error {
	var newRefs []int
	seen := map[int]bool{}
	for _, item := range items {
		if item.RefGroupID == nil || *item.RefGroupID == 0 {
			continue
		}
		rid := *item.RefGroupID
		if rid == selfID && selfID != 0 {
			return fmt.Errorf("分组不能引用自身")
		}
		if _, err := op.GroupGet(rid, ctx); err != nil {
			return fmt.Errorf("被引用的分组 %d 不存在", rid)
		}
		if !seen[rid] {
			seen[rid] = true
			newRefs = append(newRefs, rid)
		}
	}
	if selfID == 0 || len(newRefs) == 0 {
		return nil
	}
	// 构建写入后的引用图
	graph := op.GroupRefGraph()
	if graph[selfID] == nil {
		graph[selfID] = map[int]bool{}
	}
	for _, rid := range newRefs {
		graph[selfID][rid] = true
	}
	// 从 selfID 出发沿引用链 DFS，若能回到 selfID 即存在环
	visited := map[int]bool{}
	var reaches func(gid int) bool
	reaches = func(gid int) bool {
		if gid == selfID {
			return true
		}
		if visited[gid] {
			return false
		}
		visited[gid] = true
		for next := range graph[gid] {
			if reaches(next) {
				return true
			}
		}
		return false
	}
	for _, rid := range newRefs {
		clear(visited)
		if reaches(rid) {
			return fmt.Errorf("检测到循环引用：分组 %d -> 分组 %d 会形成环，请先移除对方对你的引用", selfID, rid)
		}
	}
	return nil
}

func createGroup(c *gin.Context) {
	var group model.Group
	if err := c.ShouldBindJSON(&group); err != nil {
		resp.Error(c, http.StatusBadRequest, err.Error())
		return
	}
	if group.MatchRegex != "" {
		_, err := regexp2.Compile(group.MatchRegex, regexp2.ECMAScript)
		if err != nil {
			resp.Error(c, http.StatusBadRequest, err.Error())
			return
		}
	}
	// 校验分组引用项：自引用 / 目标不存在 / 循环引用
	addReqs := make([]model.GroupItemAddRequest, 0, len(group.Items))
	for _, item := range group.Items {
		addReqs = append(addReqs, model.GroupItemAddRequest{
			ChannelID:  item.ChannelID,
			ModelName:  item.ModelName,
			RefGroupID: item.RefGroupID,
			Priority:   item.Priority,
			Weight:     item.Weight,
		})
	}
	if err := validateGroupRefs(c.Request.Context(), group.ID, addReqs); err != nil {
		resp.Error(c, http.StatusBadRequest, err.Error())
		return
	}
	if err := op.GroupCreate(&group, c.Request.Context()); err != nil {
		resp.Error(c, http.StatusInternalServerError, err.Error())
		return
	}
	resp.Success(c, group)
}

func updateGroup(c *gin.Context) {
	var req model.GroupUpdateRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		resp.Error(c, http.StatusBadRequest, err.Error())
		return
	}
	if req.MatchRegex != nil {
		_, err := regexp2.Compile(*req.MatchRegex, regexp2.ECMAScript)
		if err != nil {
			resp.Error(c, http.StatusBadRequest, err.Error())
			return
		}
	}
	// 校验新增分组引用项：自引用 / 目标不存在 / 循环引用
	if err := validateGroupRefs(c.Request.Context(), req.ID, req.ItemsToAdd); err != nil {
		resp.Error(c, http.StatusBadRequest, err.Error())
		return
	}
	group, err := op.GroupUpdate(&req, c.Request.Context())
	if err != nil {
		resp.Error(c, http.StatusInternalServerError, err.Error())
		return
	}
	resp.Success(c, group)
}

func deleteGroup(c *gin.Context) {
	id := c.Param("id")
	idNum, err := strconv.Atoi(id)
	if err != nil {
		resp.Error(c, http.StatusBadRequest, err.Error())
		return
	}
	if err := op.GroupDel(idNum, c.Request.Context()); err != nil {
		resp.Error(c, http.StatusInternalServerError, err.Error())
		return
	}
	resp.Success(c, "group deleted successfully")
}