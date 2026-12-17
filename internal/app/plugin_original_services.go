package app

import (
	"context"
	"light-media/internal/plugins/schedule"
	"slices"
	"strings"
	"time"
)

func (p *originalPluginInstance) getServices(ctx context.Context) ([]pluginScheduleDefinition, error) {
	if !slices.Contains(p.manifest.Methods, "get_service") {
		return nil, nil
	}
	unlock := p.lockOriginalMethod()
	defer unlock()
	var defs []pluginScheduleDefinition
	err := p.readSession(ctx, "get_service", &defs)
	if err == nil && len(defs) > 0 && p.manifest.ManagedPublicServices {
		err = p.validateOriginalPublicServiceClient()
	}
	if err == nil && p.installation.PluginID == "RemoteIdentifiers" {
		// The source getter constructs its CronTrigger before returning a
		// definition. Invalid cron never reaches the public job registry.
		for _, def := range defs {
			if _, err := schedule.New(def.Trigger, time.Now()); err != nil {
				return nil, err
			}
		}
	}
	return defs, err
}
func (a *App) updateOriginalPluginJobs(ctx context.Context, instance string) {
	a.pluginOriginalServicesMu.Lock()
	defer a.pluginOriginalServicesMu.Unlock()
	state := &a.pluginOriginalDirectJobs
	state.mu.Lock()
	for key := range state.jobs {
		if key.instance == instance {
			if job := state.jobs[key]; job != nil && job.sourceScanCancel != nil {
				job.sourceScanCancel()
			}
			delete(state.jobs, key)
		}
	}
	state.notifyOriginalSourceDeadlineLocked()
	state.mu.Unlock()
	value, ok := a.pluginRunningInstances.Load(instance)
	if !ok {
		return
	}
	object := value.(*originalPluginInstance)
	if !slices.Contains(object.manifest.Methods, "get_service") {
		return
	}
	enabled, err := object.getState(ctx)
	if err != nil || !enabled {
		return
	}
	defs, err := object.getServices(ctx)
	if err != nil {
		a.logStructured("ERROR", "plugins", "register_services_failed", "加载插件定时服务", pluginLogTarget(object.manifest.Name, object.manifest.PluginID, instance), logResultFailed, "读取插件定时服务失败："+a.clean(err.Error()), "", "")
		return
	}
	for _, definition := range defs {
		if definition.Trigger.Kind == "source_interval" {
			_ = a.addOriginalPluginJob(ctx, object.installation, definition)
			continue
		}
		if err := a.addOriginalPluginJob(ctx, object.installation, definition); err != nil {
			a.logStructured("ERROR", "plugins", "register_service_failed", "加载插件定时服务", pluginLogTarget(object.manifest.Name, object.manifest.PluginID, instance), logResultFailed, "注册插件定时服务「"+definition.Name+"」失败："+a.clean(err.Error()), "", "")
			a.reportOriginalPluginExecutionError(ctx, "system", "插件 "+object.manifest.Name+" 服务注册失败", nil, err)
		}
	}
}
func (a *App) addOriginalPluginJob(ctx context.Context, in PluginInstallation, definition pluginScheduleDefinition) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	value, ok := a.pluginRunningInstances.Load(in.InstanceID)
	if !ok {
		return bad("PLUGIN_NOT_LOADED", "插件未加载")
	}
	object := value.(*originalPluginInstance)
	provider, err := object.originalDisplayName(ctx)
	if err != nil {
		return err
	}
	if definition.Trigger.Kind == "source_interval" {
		return a.addOriginalSourceIntervalJob(ctx, object, definition, provider)
	}
	at := time.Now()
	trigger, triggerErr := schedule.New(definition.Trigger, at)
	options, optionsErr := originalServiceOptions(&definition)
	if optionsErr != nil {
		triggerErr = optionsErr
	}
	// Scheduler uses the prefix as the executable job identity. Its explicit
	// remove_plugin_job call removes every prior suffixed timer before replacing
	// the method, so the final declaration wins (including invalid triggers).
	timerID := in.InstanceID + "_" + definition.ID
	definition.ID, _, _ = strings.Cut(definition.ID, "|")
	if definition.MisfireGraceMS == 0 {
		definition.MisfireGraceMS = 1000
	}
	state := &a.pluginOriginalDirectJobs
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.jobs == nil {
		state.jobs = make(map[originalServiceKey]*originalDirectJob)
	}
	state.nextRegistration++
	job := &originalDirectJob{object: object, definition: definition, trigger: trigger, provider: provider, registrationOrder: state.nextRegistration, coalesceDisabled: options.coalesceDisabled, misfireUnlimited: options.unlimited, executorUnavailable: options.executorUnavailable, clockRegistered: triggerErr == nil, timerID: timerID, maxInstances: options.maxInstances}
	if triggerErr == nil {
		job.due = trigger.First(at)
		if options.hasNextRun {
			job.due = options.nextRun
		}
	}
	state.jobs[originalServiceKey{in.InstanceID, definition.ID}] = job
	state.notifyOriginalSourceDeadlineLocked()
	return triggerErr
}
