# Panda260's plugins for Silo

Plugin catalog for [Silo](https://github.com/Silo-Server/silo-server) with
all plugins by Panda260.

## Add the catalog

1. In Silo, go to **Admin → Integrations → Plugins** and open the
   **Catalog** tab.
2. Under **Repositories**, click **Add repository**.
3. Enter a **Repository name** (for example `Panda260`) and this
   **Repository URL**, then click **Add**:
   ```
   https://raw.githubusercontent.com/Panda260/silo-plugins/main/manifest.json
   ```

The plugins then show up in the catalog under **Other sources**, and Silo
picks up new versions automatically.

## Plugins

| Plugin | Description |
| --- | --- |
| [BetterPosters](https://github.com/Panda260/silo-plugin-metadata-betterposters) | Styled movie and series posters from btttr.cc |
| [NetBird](https://github.com/Panda260/silo-plugin-netbird) | Reach Silo through your NetBird network without opening public ports |
| [Upgrade Guard](https://github.com/Panda260/silo-plugin-upgrade-guard) | Holds back Radarr and Sonarr upgrades while someone is watching the file |

## How it works

`manifest.json` is generated, do not edit it by hand. A workflow reads the
latest release of every repository in `plugins.json`, checks each binary
against `checksums.txt` and its Sigstore signature, and updates the catalog.
It runs every hour and can be started by hand under **Actions → Update
catalog → Run workflow**.

To add a plugin, add its repository and plugin ID to `plugins.json`.

## License

MIT
