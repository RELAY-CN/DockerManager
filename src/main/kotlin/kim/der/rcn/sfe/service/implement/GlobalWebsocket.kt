package kim.der.rcn.sfe.service.implement

import com.fasterxml.jackson.databind.ObjectMapper
import jakarta.websocket.*
import jakarta.websocket.server.ServerEndpoint
import kim.der.rcn.sfe.utils.Tes
import org.springframework.stereotype.Component
import java.io.IOException


/**
 *
 *
 * @date 2024/8/3 下午4:42
 * @author Dr (dr@der.kim)
 */
@ServerEndpoint("/terminal")
@Component
class GlobalWebsocket {
    private val objectMapper = ObjectMapper()
    private var token: String = ""

    private lateinit var docker: Tes

    @OnOpen
    fun onOpen(session: Session) {
        this.docker = Tes {
            if (session.isOpen) {
                session.basicRemote.sendText(it)
            } else {
                this.docker.close()
            }
        }
        this.docker.innt()
        println("Connected: " + session.id)
    }

    @OnMessage
    @Throws(IOException::class)
    fun onMessage(message: String, session: Session) {
        println("Received: $message")

        // 解析 JSON 消息
        val jsonNode = objectMapper.readTree(message)
        val data = jsonNode["data"].asText()
        val key = jsonNode["key"].asText()

        when(key) {
            "BackSpace" ->docker.pipedOutputStream.write(8)
            "Tab" -> docker.pipedOutputStream.write(data.toByteArray().plus(9))
            "Enter" -> docker.pipedOutputStream.write(data.toByteArray().plus(10))
            "Ctrl+" -> {

            }
            "Alt+" -> {

            }
            "Down" -> docker.pipedOutputStream.write(0)
            "UP" -> docker.pipedOutputStream.write(0)
            "Left" -> docker.pipedOutputStream.write(0)
            "Right" -> docker.pipedOutputStream.write(0)
        }
        //this.docker.send()
        docker.pipedOutputStream.flush()
    }

    @OnClose
    fun onClose(session: Session, closeReason: CloseReason?) {
        docker.close()
        System.out.println("Disconnected: " + session.id)
    }

    @OnError
    fun onError(session: Session?, throwable: Throwable) {
        throwable.printStackTrace()
        System.err.println("Error: " + throwable.message)
    }
}