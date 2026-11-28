package agentcore

import (
	"context"
	"fmt"
	"strings"

	"github.com/covoyage/covonaut/skill"
)

const skillExtensionName = "skills"
const skillMetadataNameKey = "skill_name"
const skillMetadataSourceKey = "skill_source"
const skillMetadataSourceModel = "model_selection"

type skillExtension struct {
	BaseLifecycleHook
	agent     *Agent
	skills    []skill.Skill
	selected  []string
	readCheck func(skill.Skill) error
}

// NewSkillExtension exposes discovered skills to the model and expands
// selected or explicit skill invocations at request time.
func NewSkillExtension(skills []skill.Skill, selected []string) Extension {
	cp := make([]skill.Skill, len(skills))
	copy(cp, skills)
	return &skillExtension{
		skills:   cp,
		selected: CloneStringSlice(selected),
	}
}

func (e *skillExtension) SetReadCheck(fn func(skill.Skill) error) {
	e.readCheck = fn
}

func (e *skillExtension) allowedSkills() []skill.Skill {
	if e.readCheck == nil {
		return e.skills
	}
	out := make([]skill.Skill, 0, len(e.skills))
	for _, item := range e.skills {
		if e.readCheck(item) == nil {
			out = append(out, item)
		}
	}
	return out
}

func (e *skillExtension) expandSkill(item skill.Skill, args string) (string, error) {
	if e.readCheck != nil {
		if err := e.readCheck(item); err != nil {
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
	return skill.Index(e.allowedSkills())
}

// SetSelected updates the set of selected skills at runtime.
func (e *skillExtension) SetSelected(selected []string) {
	e.selected = selected
}

func (e *skillExtension) TransformContext(_ context.Context, msgs []Message) []Message {
	out := make([]Message, 0, len(msgs)+1)
	if selected, _ := skill.ResolveSelection(e.allowedSkills(), e.selected); len(selected) > 0 {
		if prompt := skill.ActivePrompt(selected); prompt != "" {
			out = append(out, Message{
				Role:    RoleSystem,
				Content: prompt,
			})
		}
	}
	for i, msg := range msgs {
		if msg.Role == RoleUser {
			if cmd, ok := skill.ParseCommand(msg.Content); ok {
				if item, found := skill.FindByName(e.skills, cmd.Name); found {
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
	item, found := skill.FindByName(e.skills, cmd.Name)
	if !found || item.DisableModelInvocation {
		return
	}

	if loadedSkillNames(arc.Messages)[item.Name] {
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
