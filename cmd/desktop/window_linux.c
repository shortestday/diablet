//go:build linux && cgo

#include <gtk/gtk.h>
#include <webkit2/webkit2.h>
#include "_cgo_export.h"

// Single-window UI state, accessed only on the GTK thread.
static GtkPaned *paned;
static GtkWidget *panel;
static GtkNotebook *tabs;
static GtkEntry *address;
static GtkToggleButton *share;
static WebKitWebContext *browser;
static int split = 720;

int desktop_init(void) {
    return gtk_init_check(NULL, NULL);
}

int desktop_configure(char **url, char **token) {
    GtkWidget *dialog = gtk_dialog_new_with_buttons("Diablet", NULL, GTK_DIALOG_MODAL,
        "Cancel", GTK_RESPONSE_CANCEL, "Save", GTK_RESPONSE_OK, NULL);
    GtkBox *box = GTK_BOX(gtk_dialog_get_content_area(GTK_DIALOG(dialog)));
    gtk_container_set_border_width(GTK_CONTAINER(box), 16);
    gtk_box_set_spacing(box, 6);
    GtkWidget *fields[] = {gtk_entry_new(), gtk_entry_new()};
    gtk_entry_set_visibility(GTK_ENTRY(fields[1]), FALSE);
    for (int i = 0; i < 2; i++) {
        GtkEntry *entry = GTK_ENTRY(fields[i]);
        gtk_entry_set_text(entry, i ? *token : *url);
        gtk_entry_set_width_chars(entry, 44);
        gtk_entry_set_activates_default(entry, TRUE);
        gtk_container_add(GTK_CONTAINER(box), gtk_label_new(i ? "Token" : "Server URL"));
        gtk_container_add(GTK_CONTAINER(box), fields[i]);
    }
    gtk_dialog_set_default_response(GTK_DIALOG(dialog), GTK_RESPONSE_OK);
    gtk_widget_show_all(dialog);
    int ok = gtk_dialog_run(GTK_DIALOG(dialog)) == GTK_RESPONSE_OK;
    if (ok) {
        *url = g_strdup(gtk_entry_get_text(GTK_ENTRY(fields[0])));
        *token = g_strdup(gtk_entry_get_text(GTK_ENTRY(fields[1])));
    }
    gtk_widget_destroy(dialog);
    return ok;
}

static WebKitWebContext *profile(const char *name) {
    g_autofree char *dir = g_build_filename(g_get_home_dir(), ".local", "share", "diablet-desktop", name, NULL);
    g_autofree char *cache = g_build_filename(dir, "cache", NULL);
    g_autofree char *cookies = g_build_filename(dir, "cookies.sqlite", NULL);
    g_mkdir_with_parents(dir, 0700);
    WebKitWebsiteDataManager *data = webkit_website_data_manager_new(
        "base-data-directory", dir, "base-cache-directory", cache, NULL);
    WebKitWebContext *ctx = webkit_web_context_new_with_website_data_manager(data);
    g_object_unref(data);
    webkit_web_context_set_sandbox_enabled(ctx, TRUE);
    webkit_cookie_manager_set_persistent_storage(webkit_web_context_get_cookie_manager(ctx),
        cookies, WEBKIT_COOKIE_PERSISTENT_STORAGE_SQLITE);
    return ctx;
}

static WebKitWebView *active(void) {
    int i = gtk_notebook_get_current_page(tabs);
    return i < 0 ? NULL : WEBKIT_WEB_VIEW(gtk_notebook_get_nth_page(tabs, i));
}

static void show_panel(gboolean visible) {
    if (visible == gtk_widget_get_visible(panel)) return;
    if (visible) {
        gtk_widget_show(panel);
        gtk_paned_set_position(paned, split);
    } else {
        split = gtk_paned_get_position(paned);
        gtk_widget_hide(panel);
    }
}

static void toggle_panel(GtkButton *button, gpointer data) {
    show_panel(!gtk_widget_get_visible(panel));
}

static void sync_uri(WebKitWebView *view, GParamSpec *prop, gpointer data) {
    if (!view || view != active()) return;
    const char *uri = webkit_web_view_get_uri(view);
    gtk_entry_set_text(address, uri && !g_str_equal(uri, "about:blank") ? uri : "");
}

static void switch_tab(GtkNotebook *book, GtkWidget *page, guint index, gpointer data) {
    sync_uri(WEBKIT_WEB_VIEW(page), NULL, NULL);
}

static void update_title(WebKitWebView *view, GParamSpec *prop, GtkLabel *label) {
    const char *title = webkit_web_view_get_title(view);
    gtk_label_set_text(label, title && *title ? title : "New tab");
}

static void open_tab(const char *url);

static void close_tab(WebKitWebView *view, gpointer data) {
    int i = gtk_notebook_page_num(tabs, GTK_WIDGET(view));
    if (i < 0) return;
    gtk_notebook_remove_page(tabs, i);
    if (!gtk_notebook_get_n_pages(tabs)) open_tab("about:blank");
}

static void attach_tab(WebKitWebView *view, gpointer data);

// Related views are allowed only within the browser profile. Wait for
// ready-to-show before mapping the new view, as required by WebKit.
static GtkWidget *popup(WebKitWebView *source, WebKitNavigationAction *action, gpointer data) {
    GtkWidget *child = webkit_web_view_new_with_related_view(source);
    g_signal_connect(child, "ready-to-show", G_CALLBACK(attach_tab), NULL);
    return child;
}

static void attach_tab(WebKitWebView *view, gpointer data) {
    // Web content must never hide the native sharing indicator.
    webkit_settings_set_enable_fullscreen(webkit_web_view_get_settings(view), FALSE);
    GtkWidget *header = gtk_box_new(GTK_ORIENTATION_HORIZONTAL, 4);
    GtkWidget *label = gtk_label_new("New tab");
    GtkWidget *close = gtk_button_new_with_label("×");
    gtk_button_set_relief(GTK_BUTTON(close), GTK_RELIEF_NONE);
    gtk_label_set_ellipsize(GTK_LABEL(label), PANGO_ELLIPSIZE_END);
    gtk_label_set_width_chars(GTK_LABEL(label), 14);
    gtk_label_set_max_width_chars(GTK_LABEL(label), 18);
    gtk_container_add(GTK_CONTAINER(header), label);
    gtk_container_add(GTK_CONTAINER(header), close);
    gtk_widget_show_all(header);
    g_signal_connect_object(close, "clicked", G_CALLBACK(close_tab), view, G_CONNECT_SWAPPED);
    g_signal_connect_object(view, "notify::title", G_CALLBACK(update_title), label, 0);
    g_signal_connect(view, "notify::uri", G_CALLBACK(sync_uri), NULL);
    g_signal_connect(view, "create", G_CALLBACK(popup), NULL);
    g_signal_connect(view, "close", G_CALLBACK(close_tab), NULL);
    int i = gtk_notebook_append_page(tabs, GTK_WIDGET(view), header);
    gtk_widget_show(GTK_WIDGET(view));
    show_panel(TRUE);
    gtk_notebook_set_current_page(tabs, i);
    update_title(view, NULL, GTK_LABEL(label));
    sync_uri(view, NULL, NULL);
}

static void navigate(WebKitWebView *view, const char *input) {
    g_autofree char *value = g_strdup(input);
    g_strstrip(value);
    if (!view || !*value) return;
    g_autofree char *url = NULL;
    if (g_ascii_strncasecmp(value, "https://", 8) && g_ascii_strncasecmp(value, "http://", 7)
        && !g_str_equal(value, "about:blank")) {
        if (strstr(value, "://")) return;
        url = g_strconcat("https://", value, NULL);
    }
    webkit_web_view_load_uri(view, url ? url : value);
}

static void open_tab(const char *url) {
    WebKitWebView *view = WEBKIT_WEB_VIEW(webkit_web_view_new_with_context(browser));
    attach_tab(view, NULL);
    navigate(view, url);
    if (g_str_equal(url, "about:blank")) gtk_widget_grab_focus(GTK_WIDGET(address));
}

// Never hand a chat-related view (or its cookie store) to the notebook.
static GtkWidget *chat_link(WebKitWebView *source, WebKitNavigationAction *action, gpointer data) {
    const char *uri = webkit_uri_request_get_uri(webkit_navigation_action_get_request(action));
    if (uri && webkit_navigation_action_is_user_gesture(action) &&
        (g_str_has_prefix(uri, "https://") || g_str_has_prefix(uri, "http://"))) open_tab(uri);
    return NULL;
}

static void enter_url(GtkEntry *entry, gpointer data) {
    navigate(active(), gtk_entry_get_text(entry));
}

static void new_tab(GtkButton *button, gpointer data) { open_tab("about:blank"); }
static void back(GtkButton *button, gpointer data) { if (active()) webkit_web_view_go_back(active()); }
static void forward(GtkButton *button, gpointer data) { if (active()) webkit_web_view_go_forward(active()); }
static void reload(GtkButton *button, gpointer data) { if (active()) webkit_web_view_reload(active()); }

static gboolean key(GtkWidget *win, GdkEventKey *event, gpointer data) {
    if (!(event->state & GDK_CONTROL_MASK)) return FALSE;
    guint k = gdk_keyval_to_lower(event->keyval);
    if (k == GDK_KEY_b) { toggle_panel(NULL, NULL); return TRUE; }
    if (k == GDK_KEY_t) { new_tab(NULL, NULL); return TRUE; }
    WebKitWebView *view = active();
    if (!view || !gtk_widget_get_visible(panel)) return FALSE;
    double zoom = webkit_web_view_get_zoom_level(view);
    switch (k) {
    case GDK_KEY_w: close_tab(view, NULL); return TRUE;
    case GDK_KEY_equal: case GDK_KEY_plus: case GDK_KEY_KP_Add: zoom += 0.1; break;
    case GDK_KEY_minus: case GDK_KEY_KP_Subtract: zoom -= 0.1; break;
    case GDK_KEY_0: case GDK_KEY_KP_0: zoom = 1; break;
    default: return FALSE;
    }
    webkit_web_view_set_zoom_level(view, CLAMP(zoom, 0.3, 5.0));
    return TRUE;
}

static void toggle_share(GtkToggleButton *button, gpointer handle) {
    gboolean on = gtk_toggle_button_get_active(button);
    gtk_button_set_label(GTK_BUTTON(button), on ? "Share tab: ON" : "Share tab: OFF");
    GtkStyleContext *style = gtk_widget_get_style_context(GTK_WIDGET(button));
    if (on) gtk_style_context_add_class(style, GTK_STYLE_CLASS_DESTRUCTIVE_ACTION);
    else gtk_style_context_remove_class(style, GTK_STYLE_CLASS_DESTRUCTIVE_ACTION);
    desktopToggle((uintptr_t)handle, on);
}

static void shutdown_ui(GtkWidget *win, gpointer data) {
    desktopToggle((uintptr_t)data, FALSE);
    gtk_main_quit();
}

static void button(GtkBox *box, const char *label, GCallback cb) {
    GtkWidget *b = gtk_button_new_with_label(label);
    gtk_box_pack_start(box, b, FALSE, FALSE, 0);
    g_signal_connect(b, "clicked", cb, NULL);
}

void desktop_run(char *url, char *start, uintptr_t toggle) {
    GtkWidget *win = gtk_window_new(GTK_WINDOW_TOPLEVEL);
    gtk_window_set_title(GTK_WINDOW(win), "Diablet");
    gtk_window_set_default_size(GTK_WINDOW(win), 1440, 900);
    g_signal_connect(win, "destroy", G_CALLBACK(shutdown_ui), (gpointer)toggle);
    g_signal_connect(win, "key-press-event", G_CALLBACK(key), NULL);
    GtkBox *root = GTK_BOX(gtk_box_new(GTK_ORIENTATION_VERTICAL, 0));
    gtk_container_add(GTK_CONTAINER(win), GTK_WIDGET(root));
    GtkBox *bar = GTK_BOX(gtk_box_new(GTK_ORIENTATION_HORIZONTAL, 6));
    gtk_container_set_border_width(GTK_CONTAINER(bar), 4);
    gtk_box_pack_start(root, GTK_WIDGET(bar), FALSE, FALSE, 0);
    button(bar, "Browser", G_CALLBACK(toggle_panel));
    share = GTK_TOGGLE_BUTTON(gtk_toggle_button_new_with_label("Share tab: OFF"));
    gtk_box_pack_end(bar, GTK_WIDGET(share), FALSE, FALSE, 0);
    g_signal_connect(share, "toggled", G_CALLBACK(toggle_share), (gpointer)toggle);

    paned = GTK_PANED(gtk_paned_new(GTK_ORIENTATION_HORIZONTAL));
    gtk_box_pack_start(root, GTK_WIDGET(paned), TRUE, TRUE, 0);
    WebKitWebContext *chat = profile("chat");
    browser = profile("browser");
    GtkWidget *left = webkit_web_view_new_with_context(chat);
    webkit_settings_set_enable_fullscreen(webkit_web_view_get_settings(WEBKIT_WEB_VIEW(left)), FALSE);
    gtk_paned_pack1(paned, left, TRUE, TRUE);
    g_signal_connect(left, "create", G_CALLBACK(chat_link), NULL);
    webkit_web_view_load_uri(WEBKIT_WEB_VIEW(left), url);

    panel = gtk_box_new(GTK_ORIENTATION_VERTICAL, 0);
    gtk_paned_pack2(paned, panel, TRUE, TRUE);
    gtk_paned_set_position(paned, split);
    GtkBox *nav = GTK_BOX(gtk_box_new(GTK_ORIENTATION_HORIZONTAL, 3));
    gtk_container_set_border_width(GTK_CONTAINER(nav), 4);
    gtk_box_pack_start(GTK_BOX(panel), GTK_WIDGET(nav), FALSE, FALSE, 0);
    button(nav, "←", G_CALLBACK(back));
    button(nav, "→", G_CALLBACK(forward));
    button(nav, "↻", G_CALLBACK(reload));
    address = GTK_ENTRY(gtk_entry_new());
    gtk_entry_set_placeholder_text(address, "https://");
    gtk_box_pack_start(nav, GTK_WIDGET(address), TRUE, TRUE, 0);
    g_signal_connect(address, "activate", G_CALLBACK(enter_url), NULL);
    button(nav, "+", G_CALLBACK(new_tab));
    tabs = GTK_NOTEBOOK(gtk_notebook_new());
    gtk_notebook_set_scrollable(tabs, TRUE);
    gtk_box_pack_start(GTK_BOX(panel), GTK_WIDGET(tabs), TRUE, TRUE, 0);
    g_signal_connect_after(tabs, "switch-page", G_CALLBACK(switch_tab), NULL);
    open_tab(start);
    gtk_widget_show_all(win);
    gtk_main();
    g_object_unref(chat);
    g_object_unref(browser);
}

static gboolean idle(gpointer job) {
    desktopIdle((uintptr_t)job);
    return G_SOURCE_REMOVE;
}

// Only entry from a background goroutine. No GTK/WebKit access here.
void desktop_queue(uintptr_t job) { g_idle_add(idle, (gpointer)job); }
void desktop_off(void) { gtk_toggle_button_set_active(share, FALSE); }

static void text_ready(GObject *source, GAsyncResult *result, gpointer job) {
    JSCValue *value = webkit_web_view_evaluate_javascript_finish(WEBKIT_WEB_VIEW(source), result, NULL);
    g_autofree char *json = value ? jsc_value_to_string(value) : NULL;
    desktopText((uintptr_t)job, json);
    if (value) g_object_unref(value);
}

static cairo_status_t write_png(void *data, const unsigned char *buf, unsigned int len) {
    GByteArray *png = data;
    if (len > 5 * 1024 * 1024 - png->len) return CAIRO_STATUS_WRITE_ERROR;
    g_byte_array_append(png, buf, len);
    return CAIRO_STATUS_SUCCESS;
}

static void image_ready(GObject *source, GAsyncResult *result, gpointer job) {
    WebKitWebView *view = WEBKIT_WEB_VIEW(source);
    cairo_surface_t *surface = webkit_web_view_get_snapshot_finish(view, result, NULL);
    desktopImage((uintptr_t)job, (char *)webkit_web_view_get_uri(view),
        (char *)webkit_web_view_get_title(view), surface);
}

// Worker thread: consume the standalone snapshot, without touching WebKit.
void *desktop_png(void *surface, int *length) {
    if (!surface) return NULL;
    GByteArray *png = g_byte_array_new();
    cairo_status_t status = cairo_surface_write_to_png_stream(surface, write_png, png);
    cairo_surface_destroy(surface);
    if (status != CAIRO_STATUS_SUCCESS) {
        g_byte_array_unref(png);
        return NULL;
    }
    *length = png->len;
    return g_byte_array_free(png, FALSE);
}

void desktop_read(uintptr_t job, int screenshot) {
    WebKitWebView *view = active();
    if (!view || !gtk_toggle_button_get_active(share)) {
        desktopText(job, NULL);
    } else if (screenshot) {
        webkit_web_view_get_snapshot(view, WEBKIT_SNAPSHOT_REGION_VISIBLE, WEBKIT_SNAPSHOT_OPTIONS_NONE,
            NULL, image_ready, (gpointer)job);
    } else {
        // Isolated script world: the page cannot override JSON.stringify.
        static const char script[] = "JSON.stringify({url: location.href, title: document.title, text: document.body ? document.body.innerText : \"\"})";
        webkit_web_view_evaluate_javascript(view, script, -1, "diablet-read", NULL,
            NULL, text_ready, (gpointer)job);
    }
}
