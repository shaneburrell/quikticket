package mcpsrv

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/shaneburrell/quikticket/internal/authn"
)

// registerProfileTools adds profile_update and password_change. A process
// without a database does not advertise them.
func registerProfileTools(s *mcp.Server, deps Deps) {
	if deps.Profile == nil {
		return
	}
	addProfileTools(s, deps, deps.Profile)
}

type profileToolOut struct {
	Email       string `json:"email"`
	DisplayName string `json:"display_name"`
	Title       string `json:"title"`
	Phone       string `json:"phone"`
	Locale      string `json:"locale"`
	Timezone    string `json:"timezone"`
	AvatarURL   string `json:"avatar_url"`
}

type passwordToolOut struct {
	OK bool `json:"ok"`
}

func addProfileTools(s *mcp.Server, deps Deps, auth ProfileService) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "profile_update",
		Description: "Update the signed-in user's profile: display name (required), title, phone, " +
			"locale and timezone. Empty locale becomes en-US and empty timezone becomes UTC. " +
			"Same fields the profile page edits.",
		Annotations: &mcp.ToolAnnotations{Title: "Update profile", IdempotentHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		DisplayName string `json:"display_name" jsonschema:"display name shown on tickets and the menu"`
		Title       string `json:"title,omitempty" jsonschema:"job title"`
		Phone       string `json:"phone,omitempty" jsonschema:"phone number"`
		Locale      string `json:"locale,omitempty" jsonschema:"BCP 47 locale, for example en-US"`
		Timezone    string `json:"timezone,omitempty" jsonschema:"IANA timezone, for example Europe/London"`
	}) (*mcp.CallToolResult, profileToolOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, profileToolOut{}, err
		}
		user, err := auth.UpdateProfile(c.Context(ctx), c.Actor.UserID, authn.ProfileInput{
			DisplayName: in.DisplayName, Title: in.Title, Phone: in.Phone, Locale: in.Locale, Timezone: in.Timezone,
		})
		if err != nil {
			return toolErrorOut(errText(err)), profileToolOut{}, nil
		}
		return nil, profileToolOut{
			Email: user.Email, DisplayName: user.DisplayName, Title: user.Title,
			Phone: user.Phone, Locale: user.Locale, Timezone: user.Timezone, AvatarURL: user.AvatarURL,
		}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "password_change",
		Description: "Change the signed-in user's password. current_password is checked with the " +
			"same verifier as login; new_password must be at least 10 characters. The plaintext " +
			"is never stored.",
		Annotations: &mcp.ToolAnnotations{Title: "Change password", DestructiveHint: boolPtr(true)},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		CurrentPassword string `json:"current_password" jsonschema:"password the account uses now"`
		NewPassword     string `json:"new_password" jsonschema:"replacement password, at least 10 characters"`
	}) (*mcp.CallToolResult, passwordToolOut, error) {
		c, err := deps.caller(ctx, req)
		if err != nil {
			return nil, passwordToolOut{}, err
		}
		if err := auth.ChangePassword(c.Context(ctx), c.Actor.UserID, in.CurrentPassword, in.NewPassword); err != nil {
			return toolErrorOut(errText(err)), passwordToolOut{}, nil
		}
		return nil, passwordToolOut{OK: true}, nil
	})
}
