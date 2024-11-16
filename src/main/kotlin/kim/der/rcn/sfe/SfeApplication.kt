package kim.der.rcn.sfe

import com.github.dockerjava.api.async.ResultCallback
import com.github.dockerjava.api.exception.DockerException
import com.github.dockerjava.api.model.Frame
import kim.der.rcn.sfe.utils.DockerServiceImpl
import org.jline.terminal.TerminalBuilder
import org.jline.terminal.impl.NativeSignalHandler
import org.springframework.boot.autoconfigure.SpringBootApplication
import org.springframework.boot.runApplication
import java.io.IOException
import java.io.PipedInputStream
import java.io.PipedOutputStream


@SpringBootApplication
class SfeApplication

fun main(args: Array<String>) {
    runApplication<SfeApplication>(*args)
    //test()
}

fun test() {
    val dockerClient = DockerServiceImpl.connect()
    try {
            // 创建JLine终端
            val terminal = TerminalBuilder.builder()
                .system(true)
                .nativeSignals(true)
                .signalHandler(NativeSignalHandler.SIG_IGN)
                .build();

            // 创建并执行Attach命令
            val pipedOutputStream = PipedOutputStream()
            val pipedInputStream = PipedInputStream(pipedOutputStream)

            val attachContainerCmd = dockerClient.dockerClient.attachContainerCmd("sfe")
                .withStdOut(true)
                .withStdErr(true)
                .withLogs(true)
                .withFollowStream(true)
                .withStdIn(pipedInputStream)

            attachContainerCmd.exec(object: ResultCallback.Adapter<Frame>() {
                override fun onNext(frame: Frame) {
                    print(String(frame.payload))
                }

                override fun onError(throwable: Throwable) {
                    throwable.printStackTrace()
                }

                override fun onComplete() {
                    println("附加完成")
                }
            }).use { closeable ->
                val inputThread = Thread {
                    try {
                        var ch: Int
                        while ((terminal.reader().read().also { ch = it }) != -1) {
                            pipedOutputStream.write(ch)
                            pipedOutputStream.flush()
                        }
                    } catch (e: IOException) {
                        e.printStackTrace()
                    }
                }
                inputThread.isDaemon = true
                inputThread.start()
            }
    } catch (e: DockerException) {
        e.printStackTrace()
    } catch (e: IOException) {
        e.printStackTrace()
    }
    println("程序已退出")
}
