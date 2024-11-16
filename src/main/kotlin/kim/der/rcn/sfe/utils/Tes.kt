package kim.der.rcn.sfe.utils

import com.github.dockerjava.api.async.ResultCallback
import com.github.dockerjava.api.command.AttachContainerCmd
import com.github.dockerjava.api.model.Frame
import kim.der.rcn.sfe.dataobject.DockerProp
import java.io.PipedInputStream
import java.io.PipedOutputStream
import java.net.SocketException
import kotlin.jvm.Throws

/**
 * @author Dr (dr@der.kim)
 * @date 2024/8/3 下午5:16
 */
class Tes(val result: (String)->Unit) {
    val dockerService = DockerServiceImpl.connect()
    // 创建并执行Attach命令
    val pipedOutputStream = PipedOutputStream()
    val pipedInputStream = PipedInputStream(pipedOutputStream)

    lateinit var attachContainerCmd: AttachContainerCmd

    @Throws(SocketException::class)
    fun innt() {
        if (!dockerService.inspectContainerCmd("sfe-test")) {
            dockerService.startContainer(dockerService.createContainers(
                DockerProp.RunImage(
                    "sfe-test", "test", mapOf(), mapOf("/root/server/test/data" to "/app/data")
                )
            ).id)
        }
        attachContainerCmd = dockerService.dockerClient.attachContainerCmd("sfe-test")
            .withStdOut(true)
            .withStdErr(true)
            .withLogs(true)
            .withFollowStream(true)
            .withStdIn(pipedInputStream)
        attachContainerCmd.start()
        send()
    }

    fun send() {
        attachContainerCmd.exec(object: ResultCallback.Adapter<Frame>() {
            override fun onNext(frame: Frame) {
                result(String(frame.payload))
            }

            override fun onError(throwable: Throwable) {
                throwable.printStackTrace()
            }
        }).use {
        }
    }

    fun close() {
        attachContainerCmd.close()
        pipedInputStream.close()
        pipedOutputStream.close()
    }
}
