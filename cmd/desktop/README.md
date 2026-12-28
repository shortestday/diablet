# Diablet Desktop (Linux)

Desde la raíz del repo, en Debian 13 con Go y un compilador C:

```sh
sudo apt install libgtk-3-dev libwebkit2gtk-4.1-dev pkg-config
go build -o diablet-desktop ./cmd/desktop
./diablet-desktop
```

El diálogo inicial guarda `server_url`, `token` y `start_url` en
`~/.config/diablet-desktop/config.json` (0600). Precedencia: `--url`, `--token`,
`--start-url` > `DIABLET_URL`, `DIABLET_AUTH_TOKEN` > archivo. Usa el origen
HTTPS de confianza sin ruta (HTTP solo para pruebas locales). Evita `--token`
en equipos compartidos: los argumentos pueden verse en la lista de procesos.
El chat se desbloquea en su propia página; el puente no inyecta el token.
Los perfiles `chat/` y `browser/` están separados en `~/.local/share/diablet-desktop/`.

**Share tab** empieza en **OFF**. En **ON**, los procesos con acceso al socket
de Scout pueden pedir URL, título, texto o una captura visible de la pestaña
activa del navegador, incluso con el panel oculto. No compartas páginas con
información sensible. Ocultar el panel no desactiva la compartición.

- `Ctrl+B`: mostrar/ocultar navegador. Arrastra el separador para ajustar el ancho.
- `Ctrl+T` / `Ctrl+W`: nueva pestaña / cerrar la actual.
- `Ctrl++` / `Ctrl+-` / `Ctrl+0`: ampliar / reducir / restablecer zoom.
