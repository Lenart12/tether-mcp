//go:build linux && desktop

package main

/*
#cgo pkg-config: gtk+-3.0
#include <gtk/gtk.h>
#include <gdk/gdkwayland.h>

// GTK3 asks KWin for server-side decorations on undecorated Wayland windows, so KDE draws a
// title bar above ours. Announcing CSD tells the compositor we draw our own (the web UI does).
static void tether_announce(GtkWidget *widget, gpointer data) {
	GdkWindow *w = gtk_widget_get_window(widget);
	if (w && GDK_IS_WAYLAND_WINDOW(w)) gdk_wayland_window_announce_csd(w);
}

static gboolean tether_frameless(gpointer data) {
	GList *wins = gtk_window_list_toplevels();
	for (GList *it = wins; it; it = it->next) {
		GtkWindow *win = GTK_WINDOW(it->data);
		if (gtk_window_get_decorated(win)) continue;
		if (gtk_widget_get_realized(GTK_WIDGET(win))) tether_announce(GTK_WIDGET(win), NULL);
		else g_signal_connect(win, "realize", G_CALLBACK(tether_announce), NULL);
	}
	g_list_free(wins);
	return G_SOURCE_REMOVE;
}

static void tether_make_frameless(void) { g_idle_add(tether_frameless, NULL); }
*/
import "C"

func makeFrameless() { C.tether_make_frameless() }
