package service

import (
	"fmt"
	"slices"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	filterdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service/businessapi"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/bytedance/gopkg/util/gopool"
	"github.com/gin-gonic/gin"
)

func HandleRouteDisable(c *gin.Context, ch types.ChannelError, err *types.NewAPIError) {
	if err == nil || err.StatusCode != 401 || !ch.AutoBan || ch.IsMultiKey || !ShouldDisableChannel(err) {
		return
	}
	if _, pinned, _ := GetChannelConstraints(c).ResolvedPin(); pinned {
		return
	}
	if c != nil && c.GetInt("route_upstream_status") != 0 && c.GetInt("route_upstream_status") != 401 {
		return
	}
	filters := slices.Clone(GetChannelConstraints(c).Filters)
	reason := err.MaskSensitiveErrorWithStatusCode()
	gopool.Go(func() { disableWithBackup(ch, reason, filters) })
}

// Scheduled channel tests do not speak the asynchronous video protocol and
// must never generate a paid image just to probe recovery.
func IsMediaRoute(ch *model.Channel) bool {
	switch ch.Type {
	case constant.ChannelTypeTaskPlugin, constant.ChannelTypeOpenAISeedance, constant.ChannelTypeSeedanceDomestic, constant.ChannelTypeMobileCloudSeedance,
		constant.ChannelTypeMidjourney, constant.ChannelTypeMidjourneyPlus, constant.ChannelTypeKling, constant.ChannelTypeJimeng, constant.ChannelTypeDoubaoVideo, constant.ChannelTypeHappyHorse, constant.ChannelTypeVidu:
		return true
	}
	mapping := map[string]string{}
	if raw := ch.GetModelMapping(); raw != "" && common.UnmarshalJsonStr(raw, &mapping) != nil {
		return true
	}
	names := ch.GetModels()
	if ch.TestModel != nil {
		names = append(names, *ch.TestModel)
	}
	for _, mapped := range mapping {
		names = append(names, mapped)
	}
	for _, name := range names {
		endpoints := common.GetEndpointTypesByChannelType(ch.Type, name)
		if constant.IsAdvancedCustomChannel(ch.Type) {
			var settings dto.ChannelOtherSettings
			if ch.OtherSettings != "" && common.UnmarshalJsonStr(ch.OtherSettings, &settings) != nil {
				return true
			}
			if cfg := settings.AdvancedCustom; cfg != nil {
				endpoints = cfg.SupportedEndpointTypesForModel(name)
			}
		}
		kind := businessapi.ModelType(name, endpoints)
		if kind == "image" || kind == "video" || strings.HasPrefix(strings.ToLower(name), "happywan") {
			return true
		}
	}
	return false
}

func hasReadyBackup(ch *model.Channel, backups []*model.Channel, filters []filterdto.ChannelFilter) bool {
	if len(ch.GetGroups()) == 0 || IsMediaRoute(ch) || constant.IsAdvancedCustomChannel(ch.Type) {
		return false
	}
	var source dto.ChannelSettings
	if ch.Setting != nil && *ch.Setting != "" && common.UnmarshalJsonStr(*ch.Setting, &source) != nil {
		return false
	}
	required := common.GetEndpointTypesByChannelType(ch.Type, ch.Models)
	if len(required) == 0 {
		return false
	}
	var keys []string
	groups := map[string][]string{}
	for _, backup := range backups {
		if constant.IsAdvancedCustomChannel(backup.Type) || IsMediaRoute(backup) || strings.TrimSpace(backup.Key) == "" {
			continue
		}
		var dest dto.ChannelSettings
		if backup.Setting != nil && *backup.Setting != "" && common.UnmarshalJsonStr(*backup.Setting, &dest) != nil {
			continue
		}
		if ok, _ := model.ChannelSatisfiesFilters(backup, ch.Models, filters); !ok || source.ResponsesWebSocketEnabled && !dest.ResponsesWebSocketEnabled {
			continue
		}
		supported := common.GetEndpointTypesByChannelType(backup.Type, ch.Models)
		if slices.ContainsFunc(required, func(endpoint constant.EndpointType) bool { return !slices.Contains(supported, endpoint) }) {
			continue
		}
		for _, k := range channelRoutes(backup, ch.Models).keys {
			if k == routeKey(backup.Id, ch.Models, ch.Key) && backup.GetBaseURL() == ch.GetBaseURL() {
				continue
			}
			keys = append(keys, k)
			for _, group := range backup.GetGroups() {
				groups[group] = append(groups[group], k)
			}
		}
	}
	var states map[string]routeState
	if common.RedisEnabled && common.RDB != nil {
		var err error
		states, err = readRoutes(keys)
		if err != nil {
			return false
		}
	}
	for _, group := range ch.GetGroups() {
		if !slices.ContainsFunc(groups[group], func(k string) bool { return states[k].Until == 0 }) {
			return false
		}
	}
	return true
}

func formatNotifyType(channelId int, status int) string {
	return fmt.Sprintf("%s_%d_%d", dto.NotifyTypeChannelUpdate, channelId, status)
}

// disable & notify
func DisableChannel(channelError types.ChannelError, reason string) bool {
	return disableWithBackup(channelError, reason, nil)
}

func disableWithBackup(channelError types.ChannelError, reason string, filters []filterdto.ChannelFilter) bool {
	common.SysLog(fmt.Sprintf("通道「%s」（#%d）发生错误，准备禁用，原因：%s", channelError.ChannelName, channelError.ChannelId, common.LocalLogPreview(reason)))

	// 检查是否启用自动禁用功能
	if !channelError.AutoBan {
		common.SysLog(fmt.Sprintf("通道「%s」（#%d）未启用自动禁用功能，跳过禁用操作", channelError.ChannelName, channelError.ChannelId))
		return false
	}

	success := model.AutoChannelStatus(channelError.ChannelId, channelError.UsingKey, reason, false, func(ch *model.Channel, backups []*model.Channel) bool { return hasReadyBackup(ch, backups, filters) })
	if success {
		go notifyFeishuChannelStatus(channelError.ChannelId, channelError.ChannelName, reason, false)
		// Do not interrupt work already accepted on an established socket.
		subject := fmt.Sprintf("通道「%s」（#%d）已被禁用", channelError.ChannelName, channelError.ChannelId)
		content := fmt.Sprintf("通道「%s」（#%d）已被禁用，原因：%s", channelError.ChannelName, channelError.ChannelId, reason)
		NotifyRootUser(formatNotifyType(channelError.ChannelId, common.ChannelStatusAutoDisabled), subject, content)
	}
	return success
}

func EnableChannel(channelId int, usingKey string, channelName string) bool {
	success := model.AutoChannelStatus(channelId, usingKey, "", true, nil)
	if success {
		if common.RedisEnabled && common.RDB != nil {
			if ch, err := model.GetChannelById(channelId, true); err == nil && ch.Key == usingKey {
				r := routeAttempt{key: routeKey(channelId, ch.Models, usingKey)}
				_, _ = r.transition(common.GetTimestamp(), "verified", "")
			}
		}
		go notifyFeishuChannelStatus(channelId, channelName, "检测调用成功，满足自动启用条件", true)
		subject := fmt.Sprintf("通道「%s」（#%d）已被启用", channelName, channelId)
		content := fmt.Sprintf("通道「%s」（#%d）已被启用", channelName, channelId)
		NotifyRootUser(formatNotifyType(channelId, common.ChannelStatusEnabled), subject, content)
	}
	return success
}

func ShouldDisableChannel(err *types.NewAPIError) bool {
	if !common.AutomaticDisableChannelEnabled {
		return false
	}
	if err == nil {
		return false
	}
	if types.IsChannelError(err) {
		return true
	}
	if types.IsSkipRetryError(err) {
		return false
	}
	if operation_setting.ShouldDisableByStatusCode(err.StatusCode) {
		return true
	}

	lowerMessage := strings.ToLower(err.Error())
	search, _ := AcSearch(lowerMessage, operation_setting.AutomaticDisableKeywords, true)
	return search
}

func ShouldEnableChannel(newAPIError *types.NewAPIError, status int) bool {
	if !common.AutomaticEnableChannelEnabled {
		return false
	}
	if newAPIError != nil {
		return false
	}
	if status != common.ChannelStatusAutoDisabled {
		return false
	}
	return true
}
