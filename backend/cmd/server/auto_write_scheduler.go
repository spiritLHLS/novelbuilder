package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
	"github.com/novelbuilder/backend/internal/services"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

type autoWriteProject struct {
	id       string
	interval int
}

type autoWriteScheduleUpdate struct {
	key      string
	interval int
}

func startAutoWriteScheduler(
	serverCtx context.Context,
	db *database.DB,
	rdb *redis.Client,
	tasks *services.TaskQueueService,
	logger *zap.Logger,
) {
	go func() {
		lastRun := map[string]int64{}
		var lastRunMu sync.Mutex
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				projects, err := loadAutoWriteProjects(serverCtx, db)
				if err != nil {
					logger.Warn("auto_write project scan failed", zap.Error(err))
					continue
				}
				if len(projects) == 0 {
					continue
				}
				lastKeys := make([]string, len(projects))
				for index, project := range projects {
					lastKeys[index] = fmt.Sprintf("auto_write_last:%s", project.id)
				}
				var redisLastRuns []interface{}
				if rdb != nil {
					redisLastRuns, err = rdb.MGet(serverCtx, lastKeys...).Result()
					if err != nil {
						logger.Warn("auto_write schedule batch lookup failed", zap.Error(err))
						continue
					}
				}
				updates := make([]autoWriteScheduleUpdate, 0, len(projects))
				now := time.Now().Unix()
				for index, project := range projects {
					lastKey := lastKeys[index]
					shouldEnqueue := false
					if rdb != nil {
						if redisLastRuns[index] == nil {
							shouldEnqueue = true
						} else if lastVal, parseErr := strconv.ParseInt(fmt.Sprint(redisLastRuns[index]), 10, 64); parseErr != nil {
							logger.Warn("auto_write schedule value is invalid",
								zap.String("project_id", project.id), zap.Error(parseErr))
							continue
						} else {
							shouldEnqueue = now-lastVal >= int64(project.interval)*60
						}
					} else {
						lastRunMu.Lock()
						lastVal := lastRun[lastKey]
						shouldEnqueue = lastVal == 0 || now-lastVal >= int64(project.interval)*60
						lastRunMu.Unlock()
					}
					if !shouldEnqueue {
						continue
					}
					enqueued, enqueueErr := enqueueAutoWriteTask(serverCtx, tasks, project.id)
					if enqueueErr != nil {
						logger.Warn("auto_write enqueue failed",
							zap.String("project_id", project.id), zap.Error(enqueueErr))
						continue
					}
					if rdb != nil {
						updates = append(updates, autoWriteScheduleUpdate{key: lastKey, interval: project.interval})
					} else {
						lastRunMu.Lock()
						lastRun[lastKey] = now
						lastRunMu.Unlock()
					}
					if enqueued {
						logger.Info("auto_write task enqueued", zap.String("project_id", project.id))
					} else {
						logger.Debug("auto_write schedule coalesced with active generation",
							zap.String("project_id", project.id))
					}
				}
				persistAutoWriteSchedule(serverCtx, rdb, updates, now, logger)
			case <-serverCtx.Done():
				return
			}
		}
	}()
}

func enqueueAutoWriteTask(
	ctx context.Context,
	tasks *services.TaskQueueService,
	projectID string,
) (bool, error) {
	_, err := tasks.EnqueueExclusiveProjectTask(ctx, models.CreateTaskRequest{
		TaskType: "generate_next_chapter", ProjectID: projectID,
	})
	if errors.Is(err, services.ErrTaskAlreadyActive) {
		return false, nil
	}
	return err == nil, err
}

func loadAutoWriteProjects(ctx context.Context, db *database.DB) ([]autoWriteProject, error) {
	rows, err := db.Query(ctx,
		`SELECT p.id,p.auto_write_interval
		 FROM projects p
		 WHERE p.auto_write_enabled=TRUE AND p.status='active'
		   AND NOT EXISTS (
		     SELECT 1 FROM book_blueprints b
		     WHERE b.project_id=p.id AND b.plan_mode<>''
		       AND (b.status<>'approved' OR
		         COALESCE((SELECT MAX(chapter_num) FROM chapters WHERE project_id=p.id),0)>=
		         COALESCE((SELECT MAX(chapter_end) FROM volumes WHERE project_id=p.id),0))
		   )`)
	if err != nil {
		return nil, fmt.Errorf("query auto_write projects: %w", err)
	}
	defer rows.Close()
	projects := make([]autoWriteProject, 0)
	for rows.Next() {
		var project autoWriteProject
		if err := rows.Scan(&project.id, &project.interval); err != nil {
			return nil, fmt.Errorf("scan auto_write project: %w", err)
		}
		if project.interval <= 0 {
			project.interval = 60
		}
		projects = append(projects, project)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read auto_write projects: %w", err)
	}
	return projects, nil
}

func persistAutoWriteSchedule(
	ctx context.Context,
	rdb *redis.Client,
	updates []autoWriteScheduleUpdate,
	now int64,
	logger *zap.Logger,
) {
	if rdb == nil || len(updates) == 0 {
		return
	}
	pipeline := rdb.Pipeline()
	for _, update := range updates {
		pipeline.Set(ctx, update.key, now, time.Duration(update.interval*2)*time.Minute)
	}
	if _, err := pipeline.Exec(ctx); err != nil {
		logger.Warn("auto_write schedule batch persistence failed", zap.Error(err))
	}
}
