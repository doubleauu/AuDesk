package com.limelight;

import java.io.IOException;
import java.net.ServerSocket;
import java.net.Socket;
import java.nio.charset.StandardCharsets;
import java.util.concurrent.FutureTask;
import java.util.concurrent.TimeUnit;
import java.util.function.Supplier;

import okio.BufferedSource;
import okio.Okio;

public final class LoopbackHttpServer implements AutoCloseable {
    private final ServerSocket listener;
    private final FutureTask<Void> requests;

    public LoopbackHttpServer(ServerSocket listener, Supplier<String> response) {
        this.listener = listener;
        requests = new FutureTask<>(() -> {
            while (!listener.isClosed()) {
                try (Socket client = listener.accept();
                     BufferedSource input = Okio.buffer(Okio.source(client))) {
                    input.readUtf8LineStrict();
                    long contentLength = 0;
                    String header;
                    while (!(header = input.readUtf8LineStrict()).isEmpty()) {
                        if (header.regionMatches(true, 0, "Content-Length:", 0, 15)) {
                            contentLength = Long.parseLong(header.substring(15).trim());
                        }
                    }
                    input.skip(contentLength);
                    byte[] body = response.get().getBytes(StandardCharsets.UTF_8);
                    client.getOutputStream().write(("HTTP/1.1 200 OK\r\nContent-Length: " + body.length +
                            "\r\nConnection: close\r\n\r\n").getBytes(StandardCharsets.US_ASCII));
                    client.getOutputStream().write(body);
                } catch (IOException e) {
                    if (!listener.isClosed()) throw e;
                }
            }
            return null;
        });
        Thread thread = new Thread(requests, "loopback-http-test");
        thread.setDaemon(true);
        thread.start();
    }

    public int port() {
        return listener.getLocalPort();
    }

    @Override
    public void close() throws Exception {
        listener.close();
        requests.get(5, TimeUnit.SECONDS);
    }
}
