# Teams app for RSC permissions

Windshift posts ticket comments back into Teams threads with the app-only Graph
token. Graph accepts that only when the Teams app installed in the team grants
resource-specific consent (RSC), so this manifest declares the RSC permissions.

| RSC permission | Access | Purpose |
| --- | --- | --- |
| `ChannelMessage.Read.Group` | App-only | Read channel messages for inbound tickets |
| `ChannelMessage.Send.Group` | App-only | Post Windshift comments as thread replies |
| `TeamSettings.Read.Group` | App-only | Read team and channel metadata |

`ChannelMessage.Send.Group` is an RSC permission. It appears in the Graph
permissions reference but not in the Entra permission picker.

## Install

1. Set `webApplicationInfo.id` in `manifest.json` to your Entra app registration
   (client) id. It defaults to `a3d7192c-08a5-4a4d-85e0-a6861f8e365f`;
   `graph_client_id` on the channel must be the same app.
2. Zip `manifest.json`, `color.png`, and `outline.png` with the manifest at the
   archive root:
   `cd deploy/teams-app && zip windshift-teams.zip manifest.json color.png outline.png`
3. In Teams, upload the zip for your team, in Apps then Manage your apps, and
   accept the RSC consent prompt. A team owner or member can grant app-only RSC.
4. For a private or shared channel, also add the app to that channel.
5. Verify by posting a Windshift comment on a Teams-created ticket and checking
   the thread for the reply.

## Icons

`color.png` (192x192) and `outline.png` (32x32) were generated from
`frontend/dist/apple-touch-icon.png`. Regenerate with any 192 px and 32 px PNG.
