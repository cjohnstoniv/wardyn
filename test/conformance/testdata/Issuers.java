import java.security.KeyStore;
import java.security.MessageDigest;
import java.security.cert.X509Certificate;
import javax.net.ssl.TrustManager;
import javax.net.ssl.TrustManagerFactory;
import javax.net.ssl.X509TrustManager;

// Issuers prints the SHA-256 fingerprint of every certificate the JVM's default trust accepts as an issuer, one per line.
public class Issuers {
    public static void main(String[] args) throws Exception {
        TrustManagerFactory f = TrustManagerFactory.getInstance(TrustManagerFactory.getDefaultAlgorithm());
        f.init((KeyStore) null);
        for (TrustManager t : f.getTrustManagers()) {
            if (!(t instanceof X509TrustManager)) {
                continue;
            }
            for (X509Certificate c : ((X509TrustManager) t).getAcceptedIssuers()) {
                byte[] d = MessageDigest.getInstance("SHA-256").digest(c.getEncoded());
                StringBuilder sb = new StringBuilder();
                for (byte b : d) {
                    sb.append(String.format("%02x", b));
                }
                System.out.println(sb);
            }
        }
    }
}
