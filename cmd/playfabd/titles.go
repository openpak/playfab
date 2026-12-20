package main

// The PlayFab titles this service answers. Core Keeper and Minecraft Bedrock are always on; DOOM +
// DOOM II joins once its PlayFab TitleId is captured from the Switch client
// (docs/doom-doom2.md) and configured via the environment. One process serves
// every title on the same listener, dispatching on the console's Host like
// platforms/switch/games/klei — no new port block.
//
// Credentials, mappings and log lines stay scoped per title: the store keys
// players by title:account and the token verifier pins the title, so a Core
// Keeper ticket is never valid as a DOOM ticket.

import (
	"os"
	"strings"
)

const (
	minecraftTitle               = "20CA2"
	minecraftApplication         = "0100d71004694000"
	minecraftHost                = "20ca2.playfabapi.com"
	minecraftCustomHost          = "b980a380.minecraft.playfabapi.com"
	coreKeeperTitle              = "94845"
	coreKeeperApplication        = "010070201d1ba000"
	coreKeeperHost               = "94845.playfabapi.com"
	superAnimalRoyaleTitle       = "D36D"
	superAnimalRoyaleApplication = "0100db3011e8c000"
	superAnimalRoyaleHost        = "d36d.playfabapi.com"
	groundedTitle                = "DB8C6"
	groundedApplication          = "01006f301ae9c000"
	groundedHost                 = "db8c6.playfabapi.com"
	dungeons1Title               = "C839E"
	dungeons1Application         = "01006c100ec08000"
	dungeons1Host                = "c839e.playfabapi.com"
	dungeons2Title               = "83156"
	dungeons2StagingTitle        = "511EE"
	dungeons2Application         = "0100a7c01b792000"
	dungeons2Host                = "83156.playfabapi.com"
	dungeons2StagingHost         = "511ee.playfabapi.com"
	legendsTitle                 = "1401D"
	legendsApplication           = "01007c6012cc8000"
	legendsHost                  = "1401d.playfabapi.com"

	// DOOM + DOOM II (2024, KEX) on Switch. Switch application from
	// Blawar/titledb (US.en.json, nsuId 70010000078053). The PlayFab TitleId
	// is not published anywhere; set PLAYFAB_DOOM_TITLE once captured.
	doomApplication = "01008cb01e52e000"
)

type titleConfig struct {
	Title       string // PlayFab TitleId the SDK sends and the host carries
	Application string // Switch application id the Nintendo token must carry
	Host        string // lowercase <title>.playfabapi.com
}

func defaultTitles() map[string]titleConfig {
	titles := map[string]titleConfig{
		minecraftHost:         {Title: minecraftTitle, Application: minecraftApplication, Host: minecraftHost},
		minecraftCustomHost:   {Title: minecraftTitle, Application: minecraftApplication, Host: minecraftCustomHost},
		coreKeeperHost:        {Title: coreKeeperTitle, Application: coreKeeperApplication, Host: coreKeeperHost},
		superAnimalRoyaleHost: {Title: superAnimalRoyaleTitle, Application: superAnimalRoyaleApplication, Host: superAnimalRoyaleHost},
		groundedHost:          {Title: groundedTitle, Application: groundedApplication, Host: groundedHost},
		dungeons1Host:         {Title: dungeons1Title, Application: dungeons1Application, Host: dungeons1Host},
		dungeons2Host:         {Title: dungeons2Title, Application: dungeons2Application, Host: dungeons2Host},
		dungeons2StagingHost:  {Title: dungeons2StagingTitle, Application: dungeons2Application, Host: dungeons2StagingHost},
		legendsHost:           {Title: legendsTitle, Application: legendsApplication, Host: legendsHost},
	}
	for _, extra := range titlesFromEnv() {
		if _, reserved := titles[extra.Host]; !reserved {
			titles[extra.Host] = extra
		}
	}
	return titles
}

// titlesFromEnv reads optional titles. Today only DOOM: PLAYFAB_DOOM_TITLE is
// the captured PlayFab TitleId, PLAYFAB_DOOM_APP overrides the Switch
// application when a regional build differs. Unset title means DOOM stays
// off and its host keeps the 503 ServiceUnavailable answer.
func titlesFromEnv() []titleConfig {
	title := strings.TrimSpace(os.Getenv("PLAYFAB_DOOM_TITLE"))
	if title == "" {
		return nil
	}
	app := strings.TrimSpace(os.Getenv("PLAYFAB_DOOM_APP"))
	if app == "" {
		app = doomApplication
	}
	host := strings.ToLower(strings.TrimSpace(title)) + ".playfabapi.com"
	return []titleConfig{{Title: title, Application: app, Host: host}}
}
