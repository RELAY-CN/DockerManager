package kim.der.rcn.sfe.utils

import com.github.dockerjava.api.DockerClient
import com.github.dockerjava.api.command.CreateContainerResponse
import com.github.dockerjava.api.exception.NotFoundException
import com.github.dockerjava.api.model.*
import com.github.dockerjava.api.model.HostConfig.newHostConfig
import com.github.dockerjava.core.DefaultDockerClientConfig
import com.github.dockerjava.core.DockerClientBuilder
import com.github.dockerjava.httpclient5.ApacheDockerHttpClient
import com.google.common.collect.ImmutableSet
import kim.der.rcn.sfe.dataobject.DockerProp
import java.io.File
import java.io.InputStream
import java.time.Duration
import java.util.*
import java.util.concurrent.TimeUnit


/**
 *
 *
 * @date 2024/8/3 上午10:43
 * @author Dr (dr@der.kim)
 */
class DockerServiceImpl(
    val dockerClient: DockerClient
) {
    /**
     * 拉取镜像
     *
     * @param imageName
     * @return
     * @throws InterruptedException
     */
    fun pullImage(imageName: String): Boolean {
        var isSuccess = false
        try {
            isSuccess = dockerClient.pullImageCmd(imageName).start().awaitCompletion(30, TimeUnit.SECONDS)
        } catch (e: InterruptedException) {
            throw RuntimeException(e)
        }
        return isSuccess
    }

    /**
     * 查看镜像详细信息
     *
     * @param imageName
     * @return
     */
    fun inspectImage(imageName: String): String {
        val response = dockerClient.inspectImageCmd(imageName).exec()
        println(response.toString())
        println(JsonUtils.toJson(response))
        return JsonUtils.toJson(response)
    }

    /**
     * 删除镜像
     *
     * @param imageName
     */
    fun removeImage(imageName: String?) {
        dockerClient.removeImageCmd(imageName!!).exec()
    }

    /**
     * 构建镜像
     *
     * @param dockerProp
     * @return
     */
    fun buildImage(dockerProp: DockerProp.CreatImage): String {
        val tag = ImmutableSet.of(dockerProp.imageName + ":" + dockerProp.imageTag)
        val imageId: String = dockerClient.buildImageCmd(File(dockerProp.dockerfilePath)).withTags(tag).start().awaitImageId()
        return imageId
    }

    /**
     * 给镜像打tag
     *
     * @param dockerProp
     */
    fun tagImage(dockerProp: DockerProp.TagImage) {
        dockerClient.tagImageCmd(dockerProp.imageName, dockerProp.respository, dockerProp.tag).exec()
    }

    /**
     * 加载镜像文件
     *
     * @param inputStream
     */
    fun loadImage(inputStream: InputStream?) {
        dockerClient.loadImageCmd(inputStream!!).exec()
    }

    /**
     * 获取镜像列表
     *
     * @param dockerClient
     * @return
     */
    fun imageList(): List<Image> {
        val imageList: List<Image> = dockerClient.listImagesCmd().withShowAll(true).exec()
        return imageList
    }

    /**
     * 创建容器
     *
     * @param client
     * @return
     */
    fun createContainers(dockerProp: DockerProp.RunImage): CreateContainerResponse {
        // 端口绑定
        val portBindingList: MutableList<PortBinding> = ArrayList()
        val exposedPortList: MutableList<ExposedPort> = ArrayList()
        dockerProp.portMap.forEach { (host, container) ->
            val tcp = ExposedPort.tcp(host)
            val binding: Ports.Binding = Ports.Binding.bindPort(container)
            val ports = PortBinding(binding, tcp)
            portBindingList.add(ports)
            exposedPortList.add(tcp)
        }
        // 目录挂载
        val volumeList: MutableList<Bind> = ArrayList()
        dockerProp.pathMap.forEach { (host, container) ->
            val bind = Bind(host, Volume(container))
            volumeList.add(bind)
        }
        // 环境变量
        val envList: MutableList<String> = ArrayList()
        dockerProp.envMap.forEach { (key, value) ->
            envList.add("$key=$value")
        }

        val hostConfig = newHostConfig()
            .withPortBindings(portBindingList)
            .withBinds(volumeList)


        val container = dockerClient.createContainerCmd(dockerProp.imageName)
            .withName(dockerProp.containerName)
            .withHostConfig(hostConfig)
            .withExposedPorts(exposedPortList)
            .withEnv(envList)
            // 标准输入保持打开
            .withStdinOpen(true)
            .withTty(false)
            .exec()

        return container
    }


    /**
     * 启动容器
     *
     * @param containerId
     */
    fun startContainer(containerId: String) {
        dockerClient.startContainerCmd(containerId).exec()
    }

    /**
     * 停止容器
     *
     * @param containerId
     */
    fun stopContainer(containerId: String) {
        dockerClient.stopContainerCmd(containerId).exec()
    }

    /**
     * 判断容器是否存在
     *
     * @param containerId
     */
    fun inspectContainerCmd(containerId: String): Boolean {
        try {
            dockerClient.inspectContainerCmd(containerId).exec()
            return true
        } catch (_: NotFoundException) {
            return false
        }
    }

    /**
     * 删除容器
     *
     * @param containerId
     */
    fun removeContainer(containerId: String) {
        dockerClient.removeContainerCmd(containerId).exec()
    }

    fun ping() {
        try {
            dockerClient.pingCmd().exec()
        } catch (e: Throwable) {
        }
    }

    companion object {
        private var HOST: String = "tcp://127.0.0.1:2375"
        private var API_VERSION: String = "1.45"
        private var REGISTRY_URL: String = "https://index.docker.io/v1/"
        private val DOCKER_TLS_VERIFY: Boolean = false

        private var privateObject: DockerClient? = null

        /**
         * 连接docker服务器
         *
         * @return
         */
        fun connect(): DockerServiceImpl {
            if (privateObject != null) {
                return DockerServiceImpl(privateObject!!)
            }
            // 配置docker CLI的一些选项
            val config = DefaultDockerClientConfig.createDefaultConfigBuilder()
                .withDockerTlsVerify(DOCKER_TLS_VERIFY)
                .withDockerHost(HOST)
                .withApiVersion(API_VERSION)
                .withRegistryUrl(REGISTRY_URL)
                .build()

            // Create the Apache Docker HTTP client
            val dockerHttpClient = ApacheDockerHttpClient.Builder()
                .dockerHost(config.dockerHost)
                .maxConnections(500)
                .connectionTimeout(Duration.ofMinutes(30))
                //.responseTimeout(Duration.ofSeconds(45))
                .build()

            // Create Docker client
            val dockerClient: DockerClient = DockerClientBuilder.getInstance(config)
                .withDockerHttpClient(dockerHttpClient)
                .build()

//        val info: Info = dockerClient.infoCmd().exec()
//        val infoStr: String = JsonUtils.toJson(info)
//        println("docker的环境信息如下：=================")
//        println(infoStr)
            privateObject = dockerClient
            return DockerServiceImpl(dockerClient)
        }
    }
}