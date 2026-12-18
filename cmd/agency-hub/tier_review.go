package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/agencyhub"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func reviewTierDelivery(args []string) error {
	if len(args) != 4 || os.Getenv("OPS_GATEWAY_ID") != "gateway-production" || os.Getenv("SQL_DSN") == "" {
		return errors.New("review-tier-delivery requires domestic PostgreSQL, expected database, delivery ID, user ID and money sequence")
	}
	var ids [3]int64
	for i, text := range args[1:] {
		n, err := strconv.ParseInt(text, 10, 64)
		if err != nil || n <= 0 || strconv.FormatInt(n, 10) != text {
			return errors.New("invalid tier review scope")
		}
		ids[i] = n
	}
	db, err := gorm.Open(postgres.New(postgres.Config{DSN: os.Getenv("SQL_DSN"), PreferSimpleProtocol: true}), &gorm.Config{DisableAutomaticPing: true, Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		return errors.New("cannot configure review database")
	}
	pool, err := db.DB()
	if err != nil {
		return errors.New("review pool unavailable")
	}
	defer pool.Close()
	pool.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	result, err := agencyhub.ReviewTierDelivery(ctx, db, args[0], ids[0], ids[1], ids[2])
	if err != nil {
		return err
	}
	data, err := common.Marshal(result)
	if err != nil {
		return errors.New("cannot encode review report")
	}
	_, err = fmt.Println(string(data))
	return err
}
