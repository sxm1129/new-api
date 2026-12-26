package model

import (
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	hostreasoning "github.com/QuantumNous/new-api/setting/reasoning"
)

// TaskAliasTarget is one mapping-derived alias after cross-channel aggregation.
// Declared is empty when the same plugin resolves the alias to more than one
// declared tail (display-only; pin is disabled).
type TaskAliasTarget struct {
	Alias     string
	Declared  string
	PluginKey string
}

type taskAliasView struct {
	generation   uint64
	expiresAt    time.Time
	byFold       map[string]TaskAliasTarget
	claimsByFold map[string][]TaskAliasTarget
}

const taskAliasViewTTL = 60 * time.Second

var (
	taskAliasViewPtr   atomic.Pointer[taskAliasView]
	taskAliasRebuildMu sync.Mutex
)

// ResolveTaskModelAlias returns the mapping-derived alias target for name
// (exact or ASCII-folded). g is the caller's routing generation: a Number
// mismatch or TTL expiry rebuilds the view against that generation.
func ResolveTaskModelAlias(g *jsplugin.RoutingGeneration, name string) (TaskAliasTarget, bool) {
	if g == nil || name == "" {
		return TaskAliasTarget{}, false
	}
	view := loadFreshTaskAliasView(g)
	if view == nil {
		return TaskAliasTarget{}, false
	}
	target, ok := view.byFold[jsplugin.ASCIIFold(name)]
	return target, ok
}

// ResolveTaskModelAliasTargets returns every mapping-derived (plugin, declared)
// candidate for name, including ambiguous multi-plugin or multi-target aliases
// that ResolveTaskModelAlias drops from routing.
func ResolveTaskModelAliasTargets(g *jsplugin.RoutingGeneration, name string) []TaskAliasTarget {
	if g == nil || name == "" {
		return nil
	}
	view := loadFreshTaskAliasView(g)
	if view == nil {
		return nil
	}
	return view.claimsByFold[jsplugin.ASCIIFold(name)]
}

// ResolveTaskPluginModel matches a client model name against a plugin's
// declared models as the host protocols do: a case variant is served under
// the declared spelling, a channel alias under the alias. declared is the
// model of models the name stands for. A nil g matches exact names only.
func ResolveTaskPluginModel(g *jsplugin.RoutingGeneration, name string, models []string) (served, declared string, ok bool) {
	if slices.Contains(models, name) {
		return name, name, true
	}
	if canonical, found := g.CanonicalModel(name); found {
		if !slices.Contains(models, canonical) {
			return "", "", false
		}
		return canonical, canonical, true
	}
	target, found := ResolveTaskModelAlias(g, name)
	if !found || target.Declared == "" || !slices.Contains(models, target.Declared) {
		return "", "", false
	}
	return target.Alias, target.Declared, true
}

func loadFreshTaskAliasView(g *jsplugin.RoutingGeneration) *taskAliasView {
	view := taskAliasViewPtr.Load()
	if taskAliasViewFresh(view, g.Number) {
		return view
	}
	taskAliasRebuildMu.Lock()
	defer taskAliasRebuildMu.Unlock()
	view = taskAliasViewPtr.Load()
	if taskAliasViewFresh(view, g.Number) {
		return view
	}
	rebuilt := buildTaskAliasView(g)
	taskAliasViewPtr.Store(rebuilt)
	return rebuilt
}

func taskAliasViewFresh(view *taskAliasView, generation uint64) bool {
	return view != nil && view.generation == generation && time.Now().Before(view.expiresAt)
}

func rebuildTaskAliasView() {
	taskAliasRebuildMu.Lock()
	defer taskAliasRebuildMu.Unlock()
	taskAliasViewPtr.Store(buildTaskAliasView(jsplugin.DefaultRegistry.Generation()))
}

type taskAliasDraft struct {
	spellings []string
	byPlugin  map[string]map[string]struct{}
}

func buildTaskAliasView(generation *jsplugin.RoutingGeneration) *taskAliasView {
	genNum := uint64(0)
	if generation != nil {
		genNum = generation.Number
	}
	view := &taskAliasView{
		generation:   genNum,
		expiresAt:    time.Now().Add(taskAliasViewTTL),
		byFold:       make(map[string]TaskAliasTarget),
		claimsByFold: make(map[string][]TaskAliasTarget),
	}
	if DB == nil {
		return view
	}

	var channels []Channel
	err := DB.Select("id", "type", "models", "model_mapping", "setting").
		Where("status = ?", common.ChannelStatusEnabled).
		Find(&channels).Error
	if err != nil {
		common.SysError(common.LogText("rebuild task alias view: %s", err.Error()))
		return view
	}

	drafts := make(map[string]*taskAliasDraft)
	for i := range channels {
		channel := &channels[i]
		mappingJSON := channel.GetModelMapping()
		if mappingJSON == "" || mappingJSON == "{}" {
			continue
		}
		modelMap := make(map[string]string)
		if err := common.UnmarshalJsonStr(mappingJSON, &modelMap); err != nil {
			common.SysError(common.LogText("task alias view: channel %d model_mapping: %s", channel.Id, err.Error()))
			continue
		}
		var boundPlugins []*jsplugin.LoadedPlugin
		explicitBinding := false
		switch channel.Type {
		case constant.ChannelTypeTaskPlugin:
			if key := strings.TrimSpace(channel.GetSetting().TaskPluginKey); key != "" {
				explicitBinding = true
				if p, ok := generation.Get(key); ok {
					boundPlugins = []*jsplugin.LoadedPlugin{p}
				}
			}
		case constant.ChannelTypeNewAPI:
			if keys := channel.GetSetting().TaskPluginBindings(); len(keys) > 0 {
				explicitBinding = true
				for _, key := range keys {
					if p, ok := generation.Get(key); ok {
						boundPlugins = append(boundPlugins, p)
					}
				}
			}
		default:
			boundPlugins = generation.PluginsByChannelType(channel.Type)
		}
		inModels := make(map[string]struct{})
		for _, modelName := range channel.GetModels() {
			inModels[modelName] = struct{}{}
		}
		for alias, mapped := range modelMap {
			if mapped == "" {
				continue
			}
			if _, exposed := inModels[alias]; !exposed {
				continue
			}
			if _, declared := generation.CanonicalModel(alias); declared {
				continue
			}
			tail, cyclic := followChannelModelMapping(modelMap, alias)
			if cyclic {
				common.SysError(common.LogText("task alias mapping cycle dropped: channel=%d key=%q", channel.Id, alias))
				continue
			}
			declared, ok := generation.CanonicalModel(tail)
			if !ok {
				continue
			}
			matchedPlugins := make([]*jsplugin.LoadedPlugin, 0, len(boundPlugins))
			for _, p := range boundPlugins {
				if slices.Contains(p.Meta.Models, declared) {
					matchedPlugins = append(matchedPlugins, p)
				}
			}
			// Preserve model-level fallback unless the channel explicitly binds
			// task plugin(s) through TaskPluginKey or TaskPluginBindings.
			if len(matchedPlugins) == 0 && !explicitBinding {
				if p, found := generation.GetByModel(declared); found {
					matchedPlugins = []*jsplugin.LoadedPlugin{p}
				}
			}
			if len(matchedPlugins) == 0 {
				continue
			}
			fold := jsplugin.ASCIIFold(alias)
			draft := drafts[fold]
			if draft == nil {
				draft = &taskAliasDraft{byPlugin: make(map[string]map[string]struct{})}
				drafts[fold] = draft
			}
			draft.spellings = append(draft.spellings, alias)
			for _, plugin := range matchedPlugins {
				declareds := draft.byPlugin[plugin.Meta.Key]
				if declareds == nil {
					declareds = make(map[string]struct{})
					draft.byPlugin[plugin.Meta.Key] = declareds
				}
				declareds[declared] = struct{}{}
			}
		}
	}

	for fold, draft := range drafts {
		alias := draft.spellings[0]
		for _, spelling := range draft.spellings[1:] {
			if spelling < alias {
				alias = spelling
			}
		}
		candidates := make([]TaskAliasTarget, 0, len(draft.byPlugin))
		for pluginKey, declareds := range draft.byPlugin {
			for declared := range declareds {
				candidates = append(candidates, TaskAliasTarget{
					Alias:     alias,
					Declared:  declared,
					PluginKey: pluginKey,
				})
			}
		}
		sort.Slice(candidates, func(i, j int) bool {
			if candidates[i].PluginKey != candidates[j].PluginKey {
				return candidates[i].PluginKey < candidates[j].PluginKey
			}
			return candidates[i].Declared < candidates[j].Declared
		})
		view.claimsByFold[fold] = candidates
		if len(draft.byPlugin) != 1 {
			pluginKeys := make([]string, 0, len(draft.byPlugin))
			for key := range draft.byPlugin {
				pluginKeys = append(pluginKeys, key)
			}
			common.SysLog(common.LogText("task model alias %q dropped: maps to multiple plugins %v", alias, pluginKeys))
			continue
		}
		var pluginKey, declared string
		for key, declareds := range draft.byPlugin {
			pluginKey = key
			if len(declareds) == 1 {
				for name := range declareds {
					declared = name
				}
			}
		}
		view.byFold[fold] = TaskAliasTarget{
			Alias:     alias,
			Declared:  declared,
			PluginKey: pluginKey,
		}
	}
	return view
}

// lookupMappedModel returns the mapping target for name. Exact keys win.
// If the exact key is absent, a unique ASCII case-folded key is accepted so
// routing and mapping stay aligned.
func lookupMappedModel(modelMap map[string]string, name string) (string, bool) {
	if mapped, ok := modelMap[name]; ok {
		return mapped, mapped != ""
	}
	folded := jsplugin.ASCIIFold(name)
	matched := ""
	found := 0
	for key, mapped := range modelMap {
		if mapped == "" || jsplugin.ASCIIFold(key) != folded {
			continue
		}
		matched = mapped
		found++
		if found > 1 {
			return "", false
		}
	}
	return matched, found == 1
}

// followChannelModelMapping walks one channel's mapping the same way
// ModelMappedHelper does: visited-set cycle detection, self-map stops at
// the current hop, a non-self cycle is reported to the caller. Any hop whose
// exact name is unmapped also retries after stripping an @modifier suffix.
func followChannelModelMapping(modelMap map[string]string, start string) (string, bool) {
	current := start
	visited := map[string]bool{current: true}
	for {
		mapped, exists := lookupMappedModel(modelMap, current)
		lookup := current
		if !exists || mapped == "" {
			baseModel := hostreasoning.BaseModelName(current)
			if baseModel == "" || baseModel == current {
				return current, false
			}
			baseMapped, baseExists := lookupMappedModel(modelMap, baseModel)
			if !baseExists || baseMapped == "" {
				return current, false
			}
			lookup = baseModel
			mapped = baseMapped
			visited[baseModel] = true
		}
		if visited[mapped] {
			if mapped == current {
				return current, false
			}
			if mapped == lookup {
				return lookup, false
			}
			return "", true
		}
		visited[mapped] = true
		current = mapped
	}
}
