package agentcore

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/covoyage/covonaut/skill"
)

const skillExtensionName = "skills"
const skillMetadataNameKey = "skill_name"
const skillMetadataSourceKey = "skill_source"
const skillMetadataSourceModel = "model_selection"

type skillCatalogEntry struct {
	description string
	filePath    string
}

type skillExtension struct {
	BaseLifecycleHook
	mu            sync.RWMutex
	agent         *Agent
	initialSkills []skill.Skill
	skills        []skill.Skill
	selected      []string
	readCheck     func(skill.Skill) error
	refresher     func() []skill.Skill
}

// NewSkillExtension exposes discovered skills to the model and expands
// selected or explicit skill invocations at request time.
func NewSkillExtension(skills []skill.Skill, selected []string) Extension {
	cp := make([]skill.Skill, len(skills))
	copy(cp, skills)
	initial := make([]skill.Skill, len(skills))
	copy(initial, skills)
	return &skillExtension{
		initialSkills: initial,
		skills:        cp,
		selected:      CloneStringSlice(selected),
	}
}

func (e *skillExtension) SetReadCheck(fn func(skill.Skill) error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.readCheck = fn
}

// SetRefresher installs an optional live skill catalog refresher invoked at
// turn boundaries and on skill-name misses. The static SystemPromptSuffix
// stays pinned to the initial catalog to preserve KV prompt caching; live
// changes are surfaced as compact user-turn deltas.
func (e *skillExtension) SetRefresher(fn func() []skill.Skill) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.refresher = fn
}

func (e *skillExtension) refresh() []skill.Skill {
	e.mu.RLock()
	refresher := e.refresher
	e.mu.RUnlock()
	if refresher != nil {
		fresh := refresher()
		cp := make([]skill.Skill, len(fresh))
		copy(cp, fresh)
		e.mu.Lock()
		e.skills = cp
		e.mu.Unlock()
		return cp
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	cp := make([]skill.Skill, len(e.skills))
	copy(cp, e.skills)
	return cp
}

func (e *skillExtension) filterAllowed(items []skill.Skill) []skill.Skill {
	e.mu.RLock()
	check := e.readCheck
	e.mu.RUnlock()
	if check == nil {
		return items
	}
	out := make([]skill.Skill, 0, len(items))
	for _, item := range items {
		if check(item) == nil {
			out = append(out, item)
		}
	}
	return out
}

func (e *skillExtension) allowedSkills() []skill.Skill {
	e.mu.RLock()
	cp := make([]skill.Skill, len(e.skills))
	copy(cp, e.skills)
	e.mu.RUnlock()
	return e.filterAllowed(cp)
}

func (e *skillExtension) expandSkill(item skill.Skill, args string) (string, error) {
	e.mu.RLock()
	check := e.readCheck
	e.mu.RUnlock()
	if check != nil {
		if err := check(item); err != nil {
			return "", err
		}
	}
	return skill.ExplicitInvocationChecked(item, args)
}

func (e *skillExtension) Name() string { return skillExtensionName }
func (e *skillExtension) Init(_ context.Context, agent *Agent) error {
	e.agent = agent
	return nil
}
func (*skillExtension) Dispose() error                 { return nil }
func (e *skillExtension) LifecycleHook() LifecycleHook { return e }

func (e *skillExtension) SystemPromptSuffix() string {
	e.mu.RLock()
	initial := make([]skill.Skill, len(e.initialSkills))
	copy(initial, e.initialSkills)
	e.mu.RUnlock()
	return skill.Index(e.filterAllowed(initial))
}

// SetSelected updates the set of selected skills at runtime.
func (e *skillExtension) SetSelected(selected []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.selected = selected
}

func skillVisibleMap(items []skill.Skill) map[string]skillCatalogEntry {
	out := make(map[string]skillCatalogEntry, len(items))
	for _, item := range items {
		if item.DisableModelInvocation {
			continue
		}
		out[item.Name] = skillCatalogEntry{description: item.Description, filePath: item.FilePath}
	}
	return out
}

func formatSkillCatalogDelta(base, current []skill.Skill) string {
	baseMap := skillVisibleMap(base)
	currMap := skillVisibleMap(current)
	var added, updated, removed []string
	for name, entry := range currMap {
		prev, ok := baseMap[name]
		if !ok {
			added = append(added, name)
		} else if prev != entry {
			updated = append(updated, name)
		}
	}
	for name := range baseMap {
		if _, ok := currMap[name]; !ok {
			removed = append(removed, name)
		}
	}
	if len(added) == 0 && len(updated) == 0 && len(removed) == 0 {
		return ""
	}
	sort.Strings(added)
	sort.Strings(updated)
	sort.Strings(removed)
	var b strings.Builder
	b.WriteString("<skill_catalog_delta>\nThe available skill catalog changed since session start:\n")
	for _, name := range added {
		entry := currMap[name]
		fmt.Fprintf(&b, "+ %s: %s (%s)\n", name, entry.description, entry.filePath)
	}
	for _, name := range updated {
		entry := currMap[name]
		fmt.Fprintf(&b, "~ %s: %s (%s)\n", name, entry.description, entry.filePath)
	}
	for _, name := range removed {
		fmt.Fprintf(&b, "- %s (no longer available)\n", name)
	}
	b.WriteString("</skill_catalog_delta>")
	return b.String()
}

func skillListIdentityEqual(a, b []skill.Skill) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Name != b[i].Name || a[i].Description != b[i].Description ||
			a[i].FilePath != b[i].FilePath || a[i].DisableModelInvocation != b[i].DisableModelInvocation {
			return false
		}
	}
	return true
}

func (e *skillExtension) TransformContext(_ context.Context, msgs []Message) []Message {
	current := e.refresh()

	e.mu.RLock()
	initial := make([]skill.Skill, len(e.initialSkills))
	copy(initial, e.initialSkills)
	selectedNames := CloneStringSlice(e.selected)
	e.mu.RUnlock()

	unchanged := skillListIdentityEqual(initial, current)
	var allowed []skill.Skill
	if len(selectedNames) > 0 || !unchanged {
		allowed = e.filterAllowed(current)
	}

	out := make([]Message, 0, len(msgs)+2)
	if len(selectedNames) > 0 {
		if selected, _ := skill.ResolveSelection(allowed, selectedNames); len(selected) > 0 {
			if prompt := skill.ActivePrompt(selected); prompt != "" {
				out = append(out, Message{
					Role:    RoleSystem,
					Content: prompt,
				})
			}
		}
	}
	for i, msg := range msgs {
		if msg.Role == RoleUser {
			if cmd, ok := skill.ParseCommand(msg.Content); ok {
				if item, found := skill.FindByName(current, cmd.Name); found {
					expanded, err := e.expandSkill(item, cmd.Args)
					if err != nil {
						msg.Content = fmt.Sprintf("Requested skill %q cannot be loaded: %v", cmd.Name, err)
					} else {
						if i == len(msgs)-1 {
							e.emitSkillLoaded(item, "explicit_command", cmd.Args)
						}
						msg.Content = expanded
					}
				} else {
					msg.Content = fmt.Sprintf("Requested skill %q was not found. Available skills: %s", cmd.Name, strings.Join(e.availableNames(), ", "))
				}
			}
		}
		out = append(out, msg)
	}
	if !unchanged {
		if delta := formatSkillCatalogDelta(e.filterAllowed(initial), allowed); delta != "" {
			out = append(out, Message{
				Role:    RoleUser,
				Name:    "covo_skill_catalog_delta",
				Content: delta,
				Metadata: map[string]any{
					"covo_synthetic_reminder": "skill_catalog_delta",
				},
			})
		}
	}
	return out
}

func (e *skillExtension) AfterModelCall(_ context.Context, arc *AgentRunContext, mcc *ModelCallContext) {
	if mcc == nil || mcc.Err != nil || mcc.Response == nil || len(mcc.Response.ToolCalls) > 0 {
		return
	}
	cmd, ok := skill.ParseCommand(mcc.Response.Content)
	if !ok {
		return
	}
	e.mu.RLock()
	current := make([]skill.Skill, len(e.skills))
	copy(current, e.skills)
	e.mu.RUnlock()
	item, found := skill.FindByName(current, cmd.Name)
	if !found {
		current = e.refresh()
		item, found = skill.FindByName(current, cmd.Name)
	}
	if !found || item.DisableModelInvocation {
		return
	}

	if loadedSkillNames(arc.Messages)[item.Name] {
		if skillModelInvocationCount(arc.Messages, item.Name) >= maxModelSkillReinvocations {
			return
		}
		e.emitSkillLoaded(item, skillMetadataSourceModel, cmd.Args)
		arc.Agent.FollowUp(Message{
			Role:    RoleSystem,
			Content: fmt.Sprintf("Skill %q is already loaded. Continue using it to solve the current task and provide the final answer.", item.Name),
			Metadata: map[string]any{
				skillMetadataNameKey:   item.Name,
				skillMetadataSourceKey: skillMetadataSourceModel,
			},
		})
	} else if expanded, err := e.expandSkill(item, cmd.Args); err != nil {
		arc.Agent.FollowUp(Message{
			Role:    RoleSystem,
			Content: fmt.Sprintf("Skill %q cannot be loaded: %v", item.Name, err),
		})
	} else {
		e.emitSkillLoaded(item, skillMetadataSourceModel, cmd.Args)
		arc.Agent.FollowUp(Message{
			Role:    RoleSystem,
			Content: expanded,
			Metadata: map[string]any{
				skillMetadataNameKey:   item.Name,
				skillMetadataSourceKey: skillMetadataSourceModel,
			},
		})
	}

	mcc.Response.Content = ""
	mcc.Response.Blocks = nil
	mcc.Response.Structured = nil
	mcc.Response.SuppressPersist = true
}

func (e *skillExtension) availableNames() []string {
	allowed := e.allowedSkills()
	names := make([]string, 0, len(allowed))
	for _, item := range allowed {
		names = append(names, item.Name)
	}
	return names
}

const maxModelSkillReinvocations = 2

func skillModelInvocationCount(msgs []Message, target string) int {
	count := 0
	for _, msg := range msgs {
		if msg.Metadata == nil {
			continue
		}
		name, _ := msg.Metadata[skillMetadataNameKey].(string)
		source, _ := msg.Metadata[skillMetadataSourceKey].(string)
		if name == target && source == skillMetadataSourceModel {
			count++
		}
	}
	return count
}

func loadedSkillNames(msgs []Message) map[string]bool {
	out := make(map[string]bool)
	for _, msg := range msgs {
		if msg.Metadata == nil {
			continue
		}
		name, _ := msg.Metadata[skillMetadataNameKey].(string)
		source, _ := msg.Metadata[skillMetadataSourceKey].(string)
		if name == "" || source != skillMetadataSourceModel {
			continue
		}
		out[name] = true
	}
	return out
}

func (e *skillExtension) emitSkillLoaded(item skill.Skill, source, args string) {
	if e.agent == nil {
		return
	}
	e.agent.EmitEvent(SkillLoadedEvent{
		baseEvent: newBase(EventSkillLoaded),
		SkillName: item.Name,
		Path:      item.FilePath,
		Source:    source,
		Arguments: strings.TrimSpace(args),
	})
}
