package model

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// AutoChannelStatus is deliberately separate from manual changes. Lock the
// same candidate rows in ID order across workers before checking coverage.
// Never persist a model-specific failure as a multi-model channel outage.
func AutoChannelStatus(id int, key, reason string, enable bool, usable func(*Channel, []*Channel) bool) bool {
	before, after := common.ChannelStatusEnabled, common.ChannelStatusAutoDisabled
	if enable {
		before, after = after, before
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	db := DB.WithContext(ctx)
	var snapshot Channel
	if err := db.Select("id", "models", "status").First(&snapshot, id).Error; err != nil || snapshot.Status != before {
		return false
	}
	ids := []int{id}
	if !enable {
		names := snapshot.GetModels()
		if len(names) != 1 || names[0] == "" {
			return false
		}
		var alternatives []int
		if err := db.Model(&Ability{}).Where("model = ? AND enabled = ?", names[0], true).Distinct("channel_id").Pluck("channel_id", &alternatives).Error; err != nil {
			return false
		}
		ids = append(ids, alternatives...)
	}
	changed := false
	err := db.Transaction(func(tx *gorm.DB) error {
		var channels []*Channel
		if err := lockForUpdate(tx).Where("id IN ?", ids).Order("id").Find(&channels).Error; err != nil {
			return err
		}
		var target *Channel
		var backups []*Channel
		var abilities []Ability
		if !enable {
			if err := tx.Where("channel_id IN ? AND model = ? AND enabled = ?", ids, snapshot.Models, true).Find(&abilities).Error; err != nil {
				return err
			}
		}
		for _, ch := range channels {
			if ch.Id == id {
				target = ch
				continue
			}
			if ch.Status == common.ChannelStatusEnabled && ch.Models != "" && slices.Contains(ch.GetModels(), snapshot.Models) {
				groups := ch.GetGroups()
				groups = slices.DeleteFunc(groups, func(group string) bool {
					return !slices.ContainsFunc(abilities, func(a Ability) bool { return a.ChannelId == ch.Id && a.Group == group })
				})
				if len(groups) > 0 {
					ch.Group = strings.Join(groups, ",")
					backups = append(backups, ch)
				}
			}
		}
		if target == nil || target.Status != before || target.Models != snapshot.Models || target.ChannelInfo.IsMultiKey || (key != "" && target.Key != key) {
			return nil
		}
		if !enable && (!target.GetAutoBan() || usable == nil || !usable(target, backups)) {
			return nil
		}
		info := target.GetOtherInfo()
		info["status_reason"], info["status_time"] = reason, common.GetTimestamp()
		target.SetOtherInfo(info)
		result := tx.Model(&Channel{}).Where("id = ? AND status = ?", id, before).Updates(map[string]any{"status": after, "other_info": target.OtherInfo})
		if result.Error != nil || result.RowsAffected != 1 {
			return result.Error
		}
		changed = true
		return tx.Model(&Ability{}).Where("channel_id = ?", id).Update("enabled", enable).Error
	})
	if err != nil || !changed {
		return false
	}
	NotifyUpstreamMappingChange()
	InitChannelCache()
	return true
}
