import java.net.InetSocketAddress;
import java.net.Proxy;
import java.net.URI;
import java.net.URL;
import javax.net.ssl.HttpsURLConnection;

// Get makes one HTTPS request, through the HTTPS_PROXY the environment names when it names one, and prints
// "OK <status>" when the TLS handshake and the request complete, else "FAIL <exception class>" and exits 1.
public class Get {
    public static void main(String[] args) throws Exception {
        Proxy proxy = Proxy.NO_PROXY;
        String hp = System.getenv("HTTPS_PROXY");
        if (hp != null && !hp.isEmpty()) {
            URI u = new URI(hp);
            proxy = new Proxy(Proxy.Type.HTTP, new InetSocketAddress(u.getHost(), u.getPort()));
        }
        try {
            HttpsURLConnection c = (HttpsURLConnection) new URL(args[0]).openConnection(proxy);
            c.setConnectTimeout(15000);
            c.setReadTimeout(15000);
            System.out.println("OK " + c.getResponseCode());
        } catch (Exception e) {
            System.out.println("FAIL " + e.getClass().getName());
            System.exit(1);
        }
    }
}
