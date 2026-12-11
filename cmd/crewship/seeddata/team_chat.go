package seeddata

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"strings"
)

// TeamChatPerson is a colleague at Harbor Goods; Role is an actual workspace RBAC role, not a new permission model.
type TeamChatPerson struct {
	Key, Email, FullName, Role, JobTitle, Message string
}

var TeamChatPeople = []TeamChatPerson{
	{Key: "thomas", Email: "thomas.team-demo@crewship.invalid", FullName: "Thomas Keller", Role: "ADMIN", JobTitle: "Platform administrator", Message: "I look after access and accounts. Please keep order and supplier updates in this channel so nothing gets lost."},
	{Key: "paul", Email: "paul.team-demo@crewship.invalid", FullName: "Paul Novak", Role: "MANAGER", JobTitle: "Product lead", Message: "Birchwood Timber raised the price of oak boards by 6%. Peter and Sofia, can we agree on what that means for the large storage box before Friday?"},
	{Key: "peter", Email: "peter.team-demo@crewship.invalid", FullName: "Peter Dvorak", Role: "MEMBER", JobTitle: "Software engineer", Message: "I will update the shop so the new box prices show up after Anna has reviewed the product page."},
	{Key: "anna", Email: "anna.team-demo@crewship.invalid", FullName: "Anna Svoboda", Role: "MANAGER", JobTitle: "Design lead", Message: "The new product photos for the oak storage boxes are ready. I will check the product page on mobile before they go live."},
	{Key: "sofia", Email: "sofia.team-demo@crewship.invalid", FullName: "Sofia Marek", Role: "MEMBER", JobTitle: "Quality engineer", Message: "I tested checkout with the new shipping rates. Parcels over 15 kg are charged correctly. I will retry the failed payment test once more."},
	{Key: "emma", Email: "emma.team-demo@crewship.invalid", FullName: "Emma Hajek", Role: "VIEWER", JobTitle: "Stakeholder", Message: "Thanks all. Orders are up compared with last month. I would like a short summary of the stock situation on Monday."},
}

//go:embed team-avatars/*.png
var teamChatAvatars embed.FS

// TeamChatAvatar returns a bundled local portrait, without an external image URL.
func TeamChatAvatar(key string) ([]byte, error) {
	return teamChatAvatars.ReadFile("team-avatars/" + key + ".png")
}

// DemoOwnerName is the shop owner the demo account represents.
const DemoOwnerName = "Clara Weiss"

// TeamChatPeopleIn returns the team-chat people with the addresses the
// team-chat seed provisions them under in workspace. Accounts are global,
// while each demo workspace needs its own people, so every address gets the
// workspace's suffix: paul.team-demo+<4-byte sha256 of the workspace id>@….
func TeamChatPeopleIn(workspace string) []TeamChatPerson {
	sum := sha256.Sum256([]byte(workspace))
	suffix := hex.EncodeToString(sum[:4])
	people := append([]TeamChatPerson(nil), TeamChatPeople...)
	for i := range people {
		if local, domain, ok := strings.Cut(people[i].Email, "@"); ok {
			people[i].Email = local + "+" + suffix + "@" + domain
		}
	}
	return people
}

// TeamChatEmail is the address of the team-chat person key in workspace
// (see TeamChatPeopleIn), or "" for an unknown key.
func TeamChatEmail(workspace, key string) string {
	for _, p := range TeamChatPeopleIn(workspace) {
		if p.Key == key {
			return p.Email
		}
	}
	return ""
}
