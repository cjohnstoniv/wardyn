import java.net.InetSocketAddress;
import java.net.Proxy;
import java.net.URI;
import java.net.URL;
import javax.net.ssl.HttpsURLConnection;

// Get makes one HTTPS request, through the HTTPS_PROXY the environment names when it names one. It prints
// "OK <status>" and exits 0 when the TLS handshake and the request complete; "UNTRUSTED <exception class>" and exits 2
// when the handshake failed because the server's certificate did not validate (an SSLHandshakeException whose cause
// chain holds a certificate validation failure); and "FAIL <exception class> <message>" and exits 1 for anything else
// (a DNS, proxy connect or timeout error is never an untrusted certificate).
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
            if (untrusted(e)) {
                System.out.println("UNTRUSTED " + e.getClass().getName());
                System.exit(2);
            }
            System.out.println("FAIL " + e.getClass().getName() + " " + e.getMessage());
            System.exit(1);
        }
    }

    private static boolean untrusted(Throwable e) {
        boolean handshake = false;
        boolean validation = false;
        int depth = 0;
        for (Throwable t = e; t != null && depth < 20; t = t.getCause(), depth++) {
            handshake |= t instanceof javax.net.ssl.SSLHandshakeException;
            validation |= t instanceof java.security.cert.CertPathValidatorException
                || t instanceof java.security.cert.CertPathBuilderException
                || t.getClass().getName().equals("sun.security.validator.ValidatorException");
        }
        return handshake && validation;
    }
}
