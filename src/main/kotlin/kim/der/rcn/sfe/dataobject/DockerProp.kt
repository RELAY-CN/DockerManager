package kim.der.rcn.sfe.dataobject

/**
 *
 *
 * @date 2024/8/3 上午10:41
 * @author Dr (dr@der.kim)
 */
object DockerProp {
    data class CreatImage(
        val imageName: String,
        val imageTag: String,
        // 挂载分卷
        val dockerfilePath: String
    )

    data class RunImage(
        val containerName: String,
        val imageName: String,
        // 端口绑定（宿主机：容器）
        val portMap: Map<Int, Int> = mutableMapOf(),
        val pathMap: Map<String, String> = mutableMapOf(),
        val envMap: Map<String, String> = mutableMapOf()
    )

    data class TagImage(
        val containerName: String,
        val imageName: String,
        val respository: String,
        val tag: String
    )
}