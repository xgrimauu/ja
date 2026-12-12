package bench;

import java.io.IOException;
import java.net.URI;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.net.http.HttpResponse;
import java.net.http.HttpResponse.BodyHandlers;
import java.time.Duration;

final class HttpBench {

    static final String EXPECTED_BODY = "{\"author\":\"John Doe\"}";

    private static final Duration TIMEOUT = Duration.ofSeconds(5);
    private static final HttpClient CLIENT = HttpClient.newBuilder()
            .version(HttpClient.Version.HTTP_1_1)
            .connectTimeout(TIMEOUT)
            .build();

    record Latency(double firstMs, double p50Ms, double p95Ms, double p99Ms, double meanMs, double requestsPerSecond) {

        String format() {
            return "first=%.2fms  p50=%.3fms  p95=%.3fms  p99=%.3fms  mean=%.3fms  (%.0f req/s)"
                    .formatted(firstMs, p50Ms, p95Ms, p99Ms, meanMs, requestsPerSecond);
        }
    }

    private HttpBench() {}

    static void getOk(int port) throws IOException, InterruptedException {
        send(request(port));
    }

    static Latency measure(int port, int warmupCount, int sampleCount) throws IOException, InterruptedException {
        HttpRequest request = request(port);
        long firstStartNanos = System.nanoTime();
        send(request);
        double firstMs = (System.nanoTime() - firstStartNanos) / 1e6;

        for (int i = 0; i < warmupCount; i++) {
            send(request);
        }

        double[] latencies = new double[sampleCount];
        long startNanos = System.nanoTime();
        for (int i = 0; i < sampleCount; i++) {
            long requestStartNanos = System.nanoTime();
            send(request);
            latencies[i] = (System.nanoTime() - requestStartNanos) / 1e6;
        }
        double totalSeconds = (System.nanoTime() - startNanos) / 1e9;

        double[] sortedLatencies = Stats.sorted(latencies);
        return new Latency(
                firstMs,
                Stats.percentile(sortedLatencies, 0.50),
                Stats.percentile(sortedLatencies, 0.95),
                Stats.percentile(sortedLatencies, 0.99),
                Stats.mean(sortedLatencies),
                sampleCount / totalSeconds);
    }

    private static HttpRequest request(int port) {
        return HttpRequest.newBuilder(URI.create("http://127.0.0.1:" + port + "/get")).timeout(TIMEOUT).GET().build();
    }

    private static void send(HttpRequest request) throws IOException, InterruptedException {
        HttpResponse<String> response = CLIENT.send(request, BodyHandlers.ofString());
        if (response.statusCode() != 200 || !EXPECTED_BODY.equals(response.body())) {
            throw new IllegalStateException("Unexpected /get response: " + response.statusCode() + " " + response.body());
        }
    }
}
