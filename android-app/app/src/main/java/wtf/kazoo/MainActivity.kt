package wtf.kazoo

import android.annotation.SuppressLint
import android.os.Bundle
import android.view.ViewGroup
import android.webkit.CookieManager
import android.webkit.WebChromeClient
import android.webkit.WebResourceRequest
import android.webkit.WebView
import android.webkit.WebViewClient
import androidx.appcompat.app.AppCompatActivity
import java.io.File
import java.net.HttpURLConnection
import java.net.URL
import kotlin.concurrent.thread

/**
 * Kazoo's Android shell: exec the bundled Go server (libkazoo.so, a real
 * arm64 executable shipped through jniLibs) and host the frontend it serves
 * in a fullscreen WebView.
 *
 * Authentication: the Go server prints KAZOO_SECRET=<hex> to stdout on
 * launch. This activity captures it, hits /auth?secret=... which sets an
 * HttpOnly session cookie, then loads / — the cookie authenticates every
 * subsequent request including media, WebSocket, and API calls.
 *
 * The secret is consumed on first use by the server; replaying it does
 * nothing. It is not logged to logcat — only the line prefix is matched
 * and the value is kept in memory.
 */
class MainActivity : AppCompatActivity() {

    private var server: Process? = null
    private lateinit var web: WebView
    @Volatile private var launchSecret: String? = null

    private val addr = "127.0.0.1:8899"

    @SuppressLint("SetJavaScriptEnabled")
    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)

        // Enable cookies so the session HttpOnly cookie works in the WebView.
        CookieManager.getInstance().setAcceptCookie(true)

        web = WebView(this).apply {
            layoutParams = ViewGroup.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT,
                ViewGroup.LayoutParams.MATCH_PARENT,
            )
            settings.javaScriptEnabled = true
            settings.domStorageEnabled = true
            settings.mediaPlaybackRequiresUserGesture = false
            webChromeClient = WebChromeClient()
            webViewClient = object : WebViewClient() {
                override fun shouldOverrideUrlLoading(view: WebView, request: WebResourceRequest): Boolean {
                    val reqHost = request.url.host ?: return true
                    // Keep the app on the local server; external links go to the browser.
                    return if (reqHost == "127.0.0.1" || reqHost == "localhost") false else {
                        startActivity(android.content.Intent(android.content.Intent.ACTION_VIEW, request.url))
                        true
                    }
                }
            }
        }
        @SuppressLint("SetJavaScriptEnabled")
        CookieManager.getInstance().setAcceptThirdPartyCookies(web, true)
        setContentView(web)

        startServerAndLoad()
    }

    private fun startServerAndLoad() {
        thread {
            try {
                if (!isUp()) {
                    val bin = File(applicationInfo.nativeLibraryDir, "libkazoo.so")
                    val home = filesDir.absolutePath
                    val music = File(getExternalFilesDir(null), "Music").apply { mkdirs() }
                    val pb = ProcessBuilder(bin.absolutePath, "serve", addr)
                    pb.environment()["HOME"] = home
                    pb.environment()["KAZOO_DEFAULT_MUSIC_DIR"] = music.absolutePath
                    pb.redirectErrorStream(true)
                    server = pb.start()
                    // Drain stdout so the child never blocks on a full pipe.
                    // Capture the one-time secret but do NOT log it to logcat.
                    thread {
                        server?.inputStream?.bufferedReader()?.useLines { lines ->
                            lines.forEach { line ->
                                if (line.startsWith("KAZOO_SECRET=") && launchSecret == null) {
                                    launchSecret = line.removePrefix("KAZOO_SECRET=").trim()
                                    // Deliberately not logged.
                                } else {
                                    android.util.Log.i("kazoo-server", line)
                                }
                            }
                        }
                    }
                }
                // Wait for the server to come up.
                val deadline = System.currentTimeMillis() + 30_000
                while (System.currentTimeMillis() < deadline && !isUp()) {
                    Thread.sleep(250)
                }
                // Bootstrap: hit /auth?secret=... to get the session cookie,
                // then load /. The WebView follows the 303 redirect to /
                // with the cookie set.
                val secret = launchSecret
                val authUrl = if (secret != null) {
                    "http://$addr/auth?secret=$secret"
                } else {
                    // No secret captured — the server was already running
                    // (e.g. activity recreation). Load / and hope the cookie
                    // from a previous bootstrap is still in the cookie jar.
                    "http://$addr/"
                }
                runOnUiThread { web.loadUrl(authUrl) }
            } catch (e: Exception) {
                android.util.Log.e("kazoo", "server start failed", e)
            }
        }
    }

    private fun isUp(): Boolean = try {
        val conn = URL("http://$addr/").openConnection() as HttpURLConnection
        conn.connectTimeout = 500
        conn.readTimeout = 500
        conn.requestMethod = "HEAD"
        // The server returns 401 for unauthenticated requests, which still
        // means it is up and ready to accept the /auth bootstrap.
        conn.responseCode in 200..401
    } catch (e: Exception) {
        false
    }

    override fun onDestroy() {
        super.onDestroy()
        if (isFinishing) {
            server?.destroy()
        }
    }
}
